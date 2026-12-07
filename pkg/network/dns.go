package network

import (
	"context"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

type namespaceWatcher struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

type dnsState struct {
	extraHost []dns.Entry
	dnsConfig *dns.Config

	mu                    sync.RWMutex
	namespaces            []string
	namespaceListFailed   bool
	watchingNamespaces    map[string]struct{}
	emptyNamespaceWatcher *namespaceWatcher
}

// GetExtraHost returns the extra DNS host entries accumulated by AddExtraRoute.
func (nm *Runtime) GetExtraHost() []dns.Entry {
	return nm.dns.extraHost
}

// setupDNS configures DNS resolution for the cluster.
func (nm *Runtime) setupDNS(ctx context.Context) error {
	podList, err := nm.cfg.GetRunningPodList(ctx)
	if err != nil {
		plog.G(ctx).Errorf("Get running pod list failed, err: %v", err)
		return err
	}
	pod := podList[0]
	plog.StepStart(ctx, "Configuring DNS")
	plog.G(ctx).Debugf("Getting DNS service IP from pod...")
	relovConf, err := util.GetDNSServiceIPFromPod(ctx, nm.cfg.Clientset, nm.cfg.Config, pod.GetName(), nm.cfg.ManagerNamespace)
	if err != nil {
		plog.G(ctx).Errorln(err)
		return err
	}

	marshal, _ := json.Marshal(relovConf)
	plog.G(ctx).Debugf("Get DNS service config: %v", string(marshal))
	var svc *v1.Service
	svc, err = nm.cfg.Clientset.CoreV1().Services(nm.cfg.ManagerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		return err
	}
	err = detectNameserver(ctx, relovConf, svc.Spec.ClusterIP, pod.Status.PodIP)
	if err != nil {
		return err
	}

	plog.G(ctx).Debugf("Adding extra domains to hosts...")
	if err = nm.AddExtraRoute(ctx, relovConf.Servers); err != nil {
		plog.G(ctx).Errorf("Add extra route failed: %v", err)
		return err
	}

	namespaces, namespaceListErr := nm.listResolvableNamespaces(ctx)

	// Discovery and bare-name search are separate policies. Other namespaces are
	// reachable only through namespace-qualified names.
	relovConf.Search = scopeSearchDomains(relovConf.Search, nm.cfg.WorkloadNamespace)
	plog.G(ctx).Debugf("Using DNS search domains: %v", relovConf.Search)

	nm.dns.mu.Lock()
	nm.dns.namespaces = slices.Clone(namespaces)
	nm.dns.namespaceListFailed = namespaceListErr != nil
	nm.dns.mu.Unlock()

	plog.G(ctx).Debugf("Listing namespace %s services...", nm.cfg.WorkloadNamespace)
	nm.dns.dnsConfig = &dns.Config{
		Config:            relovConf,
		Ns:                slices.Clone(namespaces),
		WorkloadNamespace: nm.cfg.WorkloadNamespace,
		Services:          []v1.Service{},
		ResolverServices:  nm.listServicesForHosts(ctx, namespaces),
		TunName:           nm.device.tunName,
		Hosts:             nm.dns.extraHost,
		Lock:              nm.cfg.Lock,
		HowToGetExternalName: func(domain string) (string, error) {
			ip, err := resolveDomainViaClusterDNS(ctx, relovConf.Servers, domain)
			if err != nil {
				return "", err
			}
			return ip.String(), nil
		},
	}
	plog.G(ctx).Debugf("Setting up DNS resolver on device %s...", nm.device.tunName)
	if err = nm.dns.dnsConfig.SetupDNS(ctx); err != nil {
		return err
	}
	if len(relovConf.Servers) > 0 {
		plog.StepDone(ctx, "Configured DNS (cluster DNS %s)", relovConf.Servers[0])
	} else {
		plog.StepDone(ctx, "Configured DNS")
	}

	plog.StepStart(ctx, "Writing service records to the hosts file")
	// dump service in current namespace for support DNS resolve service:port
	n, err := nm.dns.dnsConfig.AddServiceNameToHosts(ctx, nm.dns.extraHost...)
	if err != nil {
		return err
	}
	plog.StepDone(ctx, "Wrote %d service records to the hosts file (namespace %q)", n, nm.cfg.WorkloadNamespace)
	return nil
}

// listResolvableNamespaces returns the full list of namespaces to use for DNS resolution.
// A non-empty WorkloadNamespace is always first. All other namespaces are appended in
// list order, skipping empty names and duplicates. When the List call fails, only the
// workload fallback (including an uninitialized empty value) and actual error are returned.
func (nm *Runtime) listResolvableNamespaces(ctx context.Context) ([]string, error) {
	ns := []string{nm.cfg.WorkloadNamespace}
	resolved := make([]string, 0, 1)
	if nm.cfg.WorkloadNamespace != "" {
		resolved = append(resolved, nm.cfg.WorkloadNamespace)
	}
	seen := sets.New[string](resolved...)
	continueToken := ""
	for {
		list, err := nm.cfg.Clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{Limit: 500, Continue: continueToken})
		if err != nil {
			plog.G(ctx).Debugf("list namespaces for DNS search expansion failed; using only %q: %v", nm.cfg.WorkloadNamespace, err)
			return ns, err
		}
		for _, item := range list.Items {
			if item.Name != "" && !seen.Has(item.Name) {
				seen.Insert(item.Name)
				resolved = append(resolved, item.Name)
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			return resolved, nil
		}
	}
}

// listServicesForHosts lists services in the given namespaces for /etc/hosts population on macOS.
// On other OSes it returns nil. Errors listing individual namespaces are logged at debug level and ignored.
func (nm *Runtime) listServicesForHosts(ctx context.Context, namespaces []string) []v1.Service {
	if runtime.GOOS != "darwin" {
		return nil
	}
	var services []v1.Service
	for _, ns := range namespaces {
		list, err := nm.cfg.Clientset.CoreV1().Services(ns).List(ctx, metav1.ListOptions{Limit: 500})
		if err != nil {
			plog.G(ctx).Debugf("Failed to list services in namespace %q: %v", ns, err)
			continue
		}
		services = append(services, list.Items...)
	}
	return services
}

// inferKubernetesSearchDomains accepts a Service suffix only when both its
// standalone svc.<cluster-domain> entry and <cluster-domain> entry are present.
// This avoids treating an unrelated custom X.svc.* domain as Kubernetes state.
func inferKubernetesSearchDomains(search []string) (serviceSuffix, clusterDomain string) {
	for _, entry := range search {
		parts := strings.SplitN(entry, ".", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "svc") || parts[1] == "" {
			continue
		}
		for _, candidate := range search {
			if strings.EqualFold(candidate, parts[1]) {
				return entry, candidate
			}
		}
	}
	return "svc.cluster.local", "cluster.local"
}

func isNamespacedServiceSearchDomain(entry, serviceSuffix string) bool {
	if len(entry) <= len(serviceSuffix)+1 {
		return false
	}
	suffixOffset := len(entry) - len(serviceSuffix)
	if entry[suffixOffset-1] != '.' || !strings.EqualFold(entry[suffixOffset:], serviceSuffix) {
		return false
	}
	namespace := entry[:suffixOffset-1]
	return namespace != "" && !strings.Contains(namespace, ".")
}

func hasSearchDomain(search []string, candidate string) bool {
	for _, entry := range search {
		if strings.EqualFold(entry, candidate) {
			return true
		}
	}
	return false
}

// scopeSearchDomains replaces only namespace entries belonging to the validated
// Kubernetes Service suffix. Cluster-wide entries are synthesized when sparse
// resolver input omits them; unrelated custom X.svc.* entries remain untouched.
func scopeSearchDomains(search []string, workloadNamespace string) []string {
	serviceSuffix, clusterDomain := inferKubernetesSearchDomains(search)
	result := make([]string, 0, len(search)+3)
	inserted := false
	for _, entry := range search {
		if isNamespacedServiceSearchDomain(entry, serviceSuffix) {
			if !inserted && workloadNamespace != "" {
				result = append(result, workloadNamespace+"."+serviceSuffix)
				inserted = true
			}
			continue
		}
		result = append(result, entry)
	}
	if workloadNamespace != "" {
		candidate := workloadNamespace + "." + serviceSuffix
		if !hasSearchDomain(result, candidate) {
			result = append(result, candidate)
		}
	}
	if !hasSearchDomain(result, serviceSuffix) {
		result = append(result, serviceSuffix)
	}
	if !hasSearchDomain(result, clusterDomain) {
		result = append(result, clusterDomain)
	}
	return result
}

// ExtendSearchDomains adds only Kubernetes Service search suffixes for known namespaces.
// Existing search entries and their order are preserved; a corroborated Kubernetes
// suffix determines the Service suffix, with the standard suffix as fallback.
func ExtendSearchDomains(search []string, namespaces []string) []string {
	result := slices.Clone(search)
	serviceSuffix, _ := inferKubernetesSearchDomains(search)
	for _, namespace := range namespaces {
		if namespace == "" {
			continue
		}
		candidate := namespace + "." + serviceSuffix
		if !hasSearchDomain(result, candidate) {
			result = append(result, candidate)
		}
	}
	return result
}
