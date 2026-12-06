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
	"sort"
	"strings"
	"sync"
	"text/tabwriter"

	miekgdns "github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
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

	HowToGetExternalName func(name string) (string, error)

	// only set it on linux
	OSConfigurator dns.OSConfigurator
}

// AddServiceNameToHosts writes the initial service-name host entries. Unlike the
// former informer-driven design, it does NOT start a watch goroutine: service
// records now arrive server-side via the route watcher, which calls UpdateServices.
// It returns the number of host entries written.
func (c *Config) AddServiceNameToHosts(ctx context.Context, hosts ...Entry) (int, error) {
	c.Lock.Lock()
	c.extra = hosts
	combinedServices := c.hostsServicesLocked()
	appendHosts := c.generateAppendHosts(combinedServices, hosts)
	err := c.appendHosts(appendHosts)
	c.Lock.Unlock()
	if err != nil {
		plog.G(ctx).Errorf("Failed to add hosts(%s): %v", c.entryList2String(appendHosts), err)
		return 0, err
	}
	return len(appendHosts), nil
}

// UpdateServices replaces one namespace's known service set (push-driven by the
// client route watcher, which receives ServiceRecords from the traffic manager)
// and appends any new service-name host entries. Hosts are add-only, matching the
// previous informer-driven behavior. On macOS it also refreshes the per-service resolver files.
func (c *Config) UpdateServices(ctx context.Context, namespace string, services []corev1.Service) {
	c.Lock.Lock()
	services = c.replaceServiceSetLocked(namespace, services)
	appendHosts := c.generateAppendHosts(services, c.extra)
	plog.G(ctx).Debugf("UpdateServices: namespace %q, processing %d services, %d hosts entries to append", namespace, len(services), len(appendHosts))
	err := c.appendHosts(appendHosts)
	c.Lock.Unlock()
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			plog.G(ctx).Errorf("Failed to add hosts(%s) to hosts: %v", c.entryList2String(appendHosts), err)
		}
	} else if ctx.Err() == nil && len(appendHosts) > 0 {
		plog.G(ctx).Infof("Added %d hosts entries from service discovery", len(appendHosts))
	}
	c.applyResolvers(ctx)
}

func cloneServices(services []corev1.Service) []corev1.Service {
	return append([]corev1.Service(nil), services...)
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
	if c.serviceSets == nil {
		return append(cloneServices(c.ResolverServices), cloneServices(c.Services)...)
	}
	hostsServices := flattenServiceSets(c.hostsOnlyServiceSets)
	return append(hostsServices, c.Services...)
}

func (c *Config) replaceServiceSetLocked(namespace string, services []corev1.Service) []corev1.Service {
	if c.serviceSets == nil {
		c.serviceSets = make(map[string]map[string]corev1.Service)
		c.hostsOnlyServiceSets = make(map[string]map[string]corev1.Service)
		// Services are resolver-facing live state. ResolverServices are hosts-only
		// seeds and must never be flattened into Config.Services/applyResolvers.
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
		for _, service := range cloneServices(c.ResolverServices) {
			ns := service.Namespace
			if ns == "" {
				ns = namespace
			}
			if c.hostsOnlyServiceSets[ns] == nil {
				c.hostsOnlyServiceSets[ns] = make(map[string]corev1.Service)
			}
			c.hostsOnlyServiceSets[ns][service.Name] = service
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

// param: entry list is needs to added
// 1) check whether already exist, if exist not needs to add
// 2) check whether already can find this host, not needs to add
// 3) otherwise add it to hosts file
func (c *Config) appendHosts(appendHosts []Entry) error {
	if len(appendHosts) == 0 {
		return nil
	}

	existing := sets.New[Entry]().Insert(c.Hosts...)
	for _, appendHost := range appendHosts {
		if !existing.Has(appendHost) {
			existing.Insert(appendHost)
			c.Hosts = append(c.Hosts, appendHost)
		}
	}

	return c.appendHostsFile(c.entryList2String(appendHosts))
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

func (c *Config) appendHostsFile(content string) error {
	if c.writeHosts != nil {
		return c.writeHosts(content)
	}
	return withHostsFileLockAt(c.hostsPath(), func() error {
		file, err := os.OpenFile(c.hostsPath(), os.O_APPEND|os.O_WRONLY, config.FileModeFile)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = file.WriteString(content)
		return err
	})
}

func (c *Config) removeHosts() error {
	keyword := fmt.Sprintf(config.HostsDeviceKeyword, c.TunName)
	return filterHostsFileAt(c.hostsPath(), keyword)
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

func (c *Config) generateAppendHosts(serviceList []corev1.Service, hosts []Entry) []Entry {
	serviceList = preferServiceNamespaces(serviceList, c.Ns)
	const ServiceKubernetes = "kubernetes"
	// seen tracks membership in O(1); reused across the loop instead of rebuilding a set from the
	// whole entryList per service (which was O(n^2) on large clusters).
	var seen = sets.New[Entry]().Insert(c.Hosts...).Insert(hosts...)
	var entryList = seen.UnsortedList()

	// 1) add only if not exist
	for _, service := range serviceList {
		if strings.EqualFold(service.Name, ServiceKubernetes) {
			continue
		}
		var ip net.IP
		if service.Spec.ClusterIP != "" {
			ip = net.ParseIP(service.Spec.ClusterIP)
		}
		if service.Spec.ExternalName != "" {
			name, _ := c.HowToGetExternalName(service.Spec.ExternalName)
			ip = net.ParseIP(name)
		}
		if ip == nil {
			continue
		}

		var e = Entry{IP: ip.String(), Domain: service.Name}
		if !seen.Has(e) {
			seen.Insert(e)
			entryList = append([]Entry{e}, entryList...)
		}
	}

	// 2) if hosts file already contains item, not needs to add it to hosts file
	content, err2 := c.readHostsFile()
	if err2 == nil {
		reader := bufio.NewReader(strings.NewReader(string(content)))
		for {
			line, err := reader.ReadString('\n')
			for i := 0; i < len(entryList); i++ {
				// Match the domain as a whole whitespace-delimited field, not a substring:
				// hosts lines look like "<ip>\t<domain>\t\t# For dev <tun> Added by KubeVPN",
				// and HostsKeyword itself ("Added by KubeVPN") contains many letters, so a
				// substring Contains(domain) would match EVERY managed line for short
				// domains like "b" or "vpn" and wrongly drop entries that still need adding.
				if strings.Contains(line, config.HostsKeyword) && lineHasDomain(line, entryList[i].Domain) {
					entryList = append(entryList[:i], entryList[i+1:]...)
					i--
				}
			}
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				break
			}
		}
	}

	sort.SliceStable(entryList, func(i, j int) bool {
		return entryList[i].Domain > entryList[j].Domain
	})
	return entryList
}

// lineHasDomain reports whether domain appears as a whole whitespace-delimited field
// in the given hosts-file line, compared case-insensitively. It replaces a plain
// strings.Contains check: hosts lines carry the "Added by KubeVPN" marker (and IP,
// tun name, etc.), so a substring match would match short domains like "b" or "vpn"
// against the marker text on every managed line, not just the line for that domain.
// Only a whole-field match correctly identifies "this exact domain is already present".
func lineHasDomain(line, domain string) bool {
	for _, field := range strings.Fields(line) {
		if strings.EqualFold(field, domain) {
			return true
		}
	}
	return false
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
		content, err := os.ReadFile(path)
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
		return os.WriteFile(path, []byte(str), config.FileModeFile)
	})
}
