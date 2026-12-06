package dns

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"

	miekgdns "github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	"tailscale.com/net/dns"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// Config holds DNS configuration for setting up cluster DNS resolution on the local machine.
type Config struct {
	Config           *miekgdns.ClientConfig
	Ns               []string
	Services         []corev1.Service
	ResolverServices []corev1.Service // additional services used ONLY for /etc/hosts entries, not for /etc/resolver generation
	TunName          string
	HostsFile        string

	Hosts []Entry
	Lock  *sync.Mutex

	// extra is the base set of host entries (extra domains) always applied,
	// preserved so a push-driven UpdateServices can re-fold them in.
	extra                []Entry
	serviceSets          map[string]map[string]corev1.Service
	hostsOnlyServiceSets map[string]map[string]corev1.Service

	// Hosts I/O defaults to the system file and lock; tests can isolate both.
	readHosts  func() ([]byte, error)
	writeHosts func(string) error

	// Darwin resolver tests intercept generation/application without /etc/resolver.
	beforeApplyResolvers     func()
	beforeResolverGeneration func()
	applyResolverSnapshot    func(context.Context, []string, []string, []corev1.Service)

	HowToGetExternalName func(name string) (string, error)

	// only set it on linux
	OSConfigurator dns.OSConfigurator
}

// AddServiceNameToHosts writes the initial service-name and ExtraDomain host entries.
// Unlike the former informer-driven design, it does NOT start a watch goroutine:
// service records arrive server-side via the route watcher, which calls UpdateServices.
// It returns the number of managed host entries written, or zero for a no-op.
func (c *Config) AddServiceNameToHosts(ctx context.Context, hosts ...Entry) (int, error) {
	c.Lock.Lock()
	c.extra = cloneEntries(hosts)
	n, err := c.reconcileHosts(c.hostsServicesLocked())
	c.Lock.Unlock()
	if err != nil {
		plog.G(ctx).Errorf("Failed to reconcile hosts: %v", err)
		return 0, err
	}
	return n, nil
}

// UpdateNamespaces atomically applies a recovered namespace priority list and
// its scoped search domains. The live config retains its last fully applied
// Ns/search/hosts state unless hosts and platform DNS both succeed.
func (c *Config) UpdateNamespaces(ctx context.Context, namespaces []string, search []string) error {
	return c.updateNamespaces(ctx, namespaces, search, func(ctx context.Context, config *Config) error {
		return config.SetupDNS(ctx)
	})
}

// updateNamespaces performs namespace recovery against candidate copies. The
// original lock remains held throughout, while each candidate gets its own lock
// so platform-specific SetupDNS implementations (notably macOS) can lock safely.
func (c *Config) updateNamespaces(ctx context.Context, namespaces []string, search []string, setupDNS func(context.Context, *Config) error) error {
	c.Lock.Lock()
	defer c.Lock.Unlock()

	previousHosts := cloneEntries(c.Hosts)
	candidate := c.namespaceUpdateCandidate(namespaces, search)
	services := candidate.hostsServicesLocked()
	if _, err := candidate.reconcileHosts(services); err != nil {
		applyErr := fmt.Errorf("reconcile hosts after namespace update: %w", err)
		_, rollbackErr := c.reconcileHostEntries(previousHosts)
		c.Hosts = cloneEntries(previousHosts)
		if rollbackErr != nil {
			rollbackErr = fmt.Errorf("restore hosts after namespace update failure: %w", rollbackErr)
		}
		return errors.Join(applyErr, rollbackErr)
	}

	// Production setup always supplies the detected server. Tests with no server
	// have no platform resolver to update.
	if candidate.Config == nil || len(candidate.Config.Servers) == 0 {
		c.publishNamespaceUpdate(candidate)
		return nil
	}
	if err := setupDNS(ctx, candidate); err != nil {
		applyErr := fmt.Errorf("apply recovered search domains: %w", err)
		// Restore the previous desired hosts before reapplying old platform DNS.
		_, hostsRollbackErr := c.reconcileHostEntries(previousHosts)
		c.Hosts = cloneEntries(previousHosts)
		if hostsRollbackErr != nil {
			hostsRollbackErr = fmt.Errorf("restore hosts after platform DNS failure: %w", hostsRollbackErr)
		}
		previous := c.namespaceUpdateCandidate(c.Ns, c.Config.Search)
		platformRollbackErr := setupDNS(ctx, previous)
		if platformRollbackErr != nil {
			platformRollbackErr = fmt.Errorf("restore platform DNS after namespace update failure: %w", platformRollbackErr)
		}
		return errors.Join(applyErr, hostsRollbackErr, platformRollbackErr)
	}

	c.publishNamespaceUpdate(candidate)
	return nil
}

func (c *Config) namespaceUpdateCandidate(namespaces []string, search []string) *Config {
	candidate := *c
	candidate.Ns = slices.Clone(namespaces)
	candidate.Hosts = cloneEntries(c.Hosts)
	candidate.hostsOnlyServiceSets = cloneServiceSets(c.hostsOnlyServiceSets)
	if c.serviceSets == nil && candidate.hostsOnlyServiceSets == nil {
		candidate.hostsOnlyServiceSets = seedHostsOnlyServiceSets(c.ResolverServices, "")
	}
	if candidate.hostsOnlyServiceSets != nil {
		selected := make(map[string]struct{}, len(namespaces))
		for _, namespace := range namespaces {
			selected[namespace] = struct{}{}
		}
		for namespace := range candidate.hostsOnlyServiceSets {
			if _, ok := selected[namespace]; !ok {
				delete(candidate.hostsOnlyServiceSets, namespace)
			}
		}
	}
	candidate.Lock = &sync.Mutex{}
	if c.Config != nil {
		clientConfig := *c.Config
		clientConfig.Search = slices.Clone(search)
		candidate.Config = &clientConfig
	}
	return &candidate
}

func (c *Config) publishNamespaceUpdate(candidate *Config) {
	c.Ns = slices.Clone(candidate.Ns)
	if c.Config != nil && candidate.Config != nil {
		c.Config.Search = slices.Clone(candidate.Config.Search)
	}
	c.Hosts = cloneEntries(candidate.Hosts)
	c.hostsOnlyServiceSets = cloneServiceSets(candidate.hostsOnlyServiceSets)
	c.OSConfigurator = candidate.OSConfigurator
}

// UpdateServices replaces one namespace's known live service set (push-driven by
// the client route watcher) and reconciles the current TUN's managed hosts block.
// On macOS it also refreshes resolver files exclusively from live Services.
func (c *Config) UpdateServices(ctx context.Context, namespace string, services []corev1.Service) {
	c.Lock.Lock()
	services = c.replaceServiceSetLocked(namespace, services)
	plog.G(ctx).Debugf("UpdateServices: namespace %q, processing %d services in hosts view", namespace, len(services))
	n, err := c.reconcileHosts(services)
	c.Lock.Unlock()
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			plog.G(ctx).Errorf("Failed to reconcile hosts: %v", err)
		}
	} else if ctx.Err() == nil && n > 0 {
		plog.G(ctx).Infof("Reconciled %d managed hosts entries", n)
	}
	if c.beforeApplyResolvers != nil {
		c.beforeApplyResolvers()
	}
	c.applyResolvers(ctx)
}

func cloneServices(services []corev1.Service) []corev1.Service {
	return append([]corev1.Service(nil), services...)
}

func cloneServiceSets(sets map[string]map[string]corev1.Service) map[string]map[string]corev1.Service {
	if sets == nil {
		return nil
	}
	cloned := make(map[string]map[string]corev1.Service, len(sets))
	for namespace, services := range sets {
		cloned[namespace] = make(map[string]corev1.Service, len(services))
		for name, service := range services {
			cloned[namespace][name] = service
		}
	}
	return cloned
}

func flattenServiceSets(sets map[string]map[string]corev1.Service) []corev1.Service {
	namespaces := make([]string, 0, len(sets))
	for namespace := range sets {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	var result []corev1.Service
	for _, namespace := range namespaces {
		set := sets[namespace]
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			result = append(result, set[name])
		}
	}
	return result
}

func (c *Config) hostsServicesLocked() []corev1.Service {
	if c.serviceSets == nil && c.hostsOnlyServiceSets == nil {
		return append(cloneServices(c.ResolverServices), cloneServices(c.Services)...)
	}
	hostsServices := flattenServiceSets(c.hostsOnlyServiceSets)
	return append(hostsServices, c.Services...)
}

func seedHostsOnlyServiceSets(services []corev1.Service, fallbackNamespace string) map[string]map[string]corev1.Service {
	sets := make(map[string]map[string]corev1.Service)
	for _, service := range cloneServices(services) {
		namespace := service.Namespace
		if namespace == "" {
			namespace = fallbackNamespace
		}
		if sets[namespace] == nil {
			sets[namespace] = make(map[string]corev1.Service)
		}
		sets[namespace][service.Name] = service
	}
	return sets
}

func (c *Config) replaceServiceSetLocked(namespace string, services []corev1.Service) []corev1.Service {
	if c.serviceSets == nil {
		c.serviceSets = make(map[string]map[string]corev1.Service)
		if c.hostsOnlyServiceSets == nil {
			c.hostsOnlyServiceSets = seedHostsOnlyServiceSets(c.ResolverServices, namespace)
		}
		// Services are resolver-facing live state. ResolverServices are hosts-only
		// seeds and must never be flattened into Config.Services/applyResolvers.
		// A non-nil hosts-only map published by recovery is already pruned and must
		// not be replaced or reseeded when the first live snapshot arrives late.
		for _, service := range cloneServices(c.Services) {
			ns := service.Namespace
			if ns == "" {
				ns = namespace
			}
			if c.serviceSets[ns] == nil {
				c.serviceSets[ns] = make(map[string]corev1.Service)
			}
			c.serviceSets[ns][service.Name] = service
		}
	}
	set := make(map[string]corev1.Service, len(services))
	for _, service := range services {
		ns := service.Namespace
		if ns == "" {
			ns = namespace
		}
		service.Namespace = ns
		set[service.Name] = service
	}
	c.serviceSets[namespace] = set
	// The first live snapshot supersedes only this namespace's hosts-only seed.
	// Seeds for namespaces without a live snapshot continue feeding hosts generation.
	delete(c.hostsOnlyServiceSets, namespace)
	c.Services = flattenServiceSets(c.serviceSets)
	return c.hostsServicesLocked()
}

// managedHostEntries builds the complete current-TUN hosts view without touching
// live Service discovery state. Exact duplicate entries are emitted only once.
func (c *Config) managedHostEntries(services []corev1.Service) ([]Entry, error) {
	serviceList := preferServiceNamespaces(services, c.Ns)
	var desired []Entry
	for _, service := range serviceList {
		if strings.EqualFold(service.Name, "kubernetes") {
			continue
		}
		var ip net.IP
		if service.Spec.ClusterIP != "" {
			ip = net.ParseIP(service.Spec.ClusterIP)
		}
		if service.Spec.ExternalName != "" && c.HowToGetExternalName != nil {
			name, err := c.HowToGetExternalName(service.Spec.ExternalName)
			if err != nil {
				return nil, fmt.Errorf("resolve external name %q for service %s/%s: %w", service.Spec.ExternalName, service.Namespace, service.Name, err)
			}
			ip = net.ParseIP(name)
		}
		if ip != nil {
			desired = append(desired, Entry{IP: ip.String(), Domain: service.Name})
		}
	}
	sort.SliceStable(desired, func(i, j int) bool { return desired[i].Domain > desired[j].Domain })

	managed := append(cloneEntries(c.extra), desired...)
	unique := make([]Entry, 0, len(managed))
	seen := make(map[Entry]struct{}, len(managed))
	for _, entry := range managed {
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		unique = append(unique, entry)
	}
	return unique, nil
}

// reconcileHosts replaces only rows owned by the current TUN. All default file
// I/O occurs in one inter-process lock; installing both test hooks bypasses that
// lock just as the previous test harness did. Live Config.Services is untouched.
func (c *Config) reconcileHosts(services []corev1.Service) (int, error) {
	managed, err := c.managedHostEntries(services)
	if err != nil {
		return 0, err
	}
	return c.reconcileHostEntries(managed)
}

// reconcileHostEntries restores an exact desired managed-entry snapshot without
// resolving Services again. It is shared by normal reconciliation and rollback.
func (c *Config) reconcileHostEntries(managed []Entry) (int, error) {
	reconcile := func() (int, error) {
		content, err := c.readHostsFile()
		if err != nil {
			return 0, err
		}
		keyword := fmt.Sprintf(config.HostsDeviceKeyword, c.TunName)
		var retained strings.Builder
		reader := bufio.NewReader(bytes.NewReader(content))
		for {
			line, readErr := reader.ReadString('\n')
			if !strings.Contains(line, keyword) {
				retained.WriteString(line)
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return 0, readErr
			}
		}

		next := retained.String()
		managedContent := strings.TrimPrefix(c.entryList2String(managed), "\n")
		if managedContent != "" {
			if next != "" && !strings.HasSuffix(next, "\n") {
				next += "\n"
			}
			next += managedContent
		}
		if next == string(content) {
			c.Hosts = cloneEntries(managed)
			return 0, nil
		}
		if err = c.replaceHostsFile(next); err != nil {
			return 0, err
		}
		c.Hosts = cloneEntries(managed)
		return len(managed), nil
	}

	if c.readHosts != nil && c.writeHosts != nil {
		return reconcile()
	}
	var n int
	err := withHostsFileLockAt(c.hostsPath(), func() error {
		var err error
		n, err = reconcile()
		return err
	})
	return n, err
}

func cloneEntries(entries []Entry) []Entry {
	return append([]Entry(nil), entries...)
}

func (c *Config) hostsPath() string {
	if c.HostsFile != "" {
		return c.HostsFile
	}
	return getHostFile()
}

func (c *Config) readHostsFile() ([]byte, error) {
	if c.readHosts != nil {
		return c.readHosts()
	}
	return os.ReadFile(c.hostsPath())
}

// replaceHostsFile writes a complete hosts file without creating a missing path.
// The caller holds the inter-process lock whenever any default file I/O is used.
func (c *Config) replaceHostsFile(content string) error {
	if c.writeHosts != nil {
		return c.writeHosts(content)
	}
	return replaceHostsFileAt(c.hostsPath(), content)
}

func replaceHostsFileAt(path, content string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, config.FileModeFile)
	if err != nil {
		return err
	}
	n, writeErr := file.WriteString(content)
	if writeErr == nil && n != len(content) {
		writeErr = io.ErrShortWrite
	}
	return errors.Join(writeErr, file.Close())
}

func (c *Config) removeHosts() error {
	keyword := fmt.Sprintf(config.HostsDeviceKeyword, c.TunName)
	filter := func() error {
		return filterHostsFileAtRead(keyword, c.readHostsFile, c.replaceHostsFile)
	}
	if c.readHosts != nil && c.writeHosts != nil {
		return filter()
	}
	return withHostsFileLockAt(c.hostsPath(), filter)
}

// Entry represents a single IP-to-domain mapping for the system hosts file.
type Entry struct {
	IP     string
	Domain string
}

func (c *Config) entryList2String(entryList []Entry) string {
	var sb = new(bytes.Buffer)
	w := tabwriter.NewWriter(sb, 1, 1, 1, ' ', 0)
	for _, e := range entryList {
		_, _ = fmt.Fprintf(w, "\n%s\t%s\t%s\t%s", e.IP, e.Domain, "", fmt.Sprintf(config.HostsDeviceKeyword, c.TunName))
	}
	_ = w.Flush()
	return sb.String()
}

// preferServiceNamespaces selects one short-name owner per Service name. Ns is
// ordered with the workload namespace first, matching DNS search precedence.
func preferServiceNamespaces(serviceList []corev1.Service, namespacePriority []string) []corev1.Service {
	if len(namespacePriority) == 0 || len(serviceList) < 2 {
		return serviceList
	}
	rank := make(map[string]int, len(namespacePriority))
	for i, namespace := range namespacePriority {
		if _, ok := rank[namespace]; !ok {
			rank[namespace] = i
		}
	}
	selected := make(map[string]int, len(serviceList))
	for i, service := range serviceList {
		previous, ok := selected[service.Name]
		if !ok || rank[service.Namespace] < rank[serviceList[previous].Namespace] {
			selected[service.Name] = i
		}
	}
	if len(selected) == len(serviceList) {
		return serviceList
	}
	result := make([]corev1.Service, 0, len(selected))
	for i, service := range serviceList {
		if selected[service.Name] == i {
			result = append(result, service)
		}
	}
	return result
}

// CleanupHosts removes all KubeVPN-managed entries from the system hosts file.
func CleanupHosts() error {
	return filterHostsFile(config.HostsKeyword)
}

// filterHostsFile removes all lines containing the given keyword from the hosts file.
func filterHostsFile(keyword string) error {
	return filterHostsFileAt(getHostFile(), keyword)
}

func filterHostsFileAt(path, keyword string) error {
	return withHostsFileLockAt(path, func() error {
		return filterHostsFileAtRead(keyword,
			func() ([]byte, error) { return os.ReadFile(path) },
			func(content string) error { return replaceHostsFileAt(path, content) },
		)
	})
}

func filterHostsFileAtRead(keyword string, readHosts func() ([]byte, error), writeHosts func(string) error) error {
	content, err := readHosts()
	if err != nil {
		return err
	}
	if !strings.Contains(string(content), config.HostsKeyword) {
		return nil
	}

	var retain []string
	reader := bufio.NewReader(bytes.NewReader(content))
	for {
		line, readErr := reader.ReadString('\n')
		if !strings.Contains(line, keyword) {
			retain = append(retain, line)
		}
		if errors.Is(readErr, io.EOF) {
			break
		} else if readErr != nil {
			return readErr
		}
	}
	if len(retain) == 0 {
		return fmt.Errorf("hosts file would be empty after filtering")
	}

	var sb strings.Builder
	for _, s := range retain {
		sb.WriteString(s)
	}
	str := strings.TrimSuffix(sb.String(), "\n")
	return writeHosts(str)
}
