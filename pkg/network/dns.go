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

	ns, namespaceListErr := nm.listResolvableNamespaces(ctx)

	// Extend search domains to include all namespaces for cross-namespace short-name resolution
	// This fixes the case where user connects to "kubevpn" namespace but proxies workloads
	// in "default" namespace: short name "reviews" resolves as "reviews.default.svc.cluster.local"
	relovConf.Search = ExtendSearchDomains(relovConf.Search, ns)
	plog.G(ctx).Debugf("Using DNS search domains: %v", relovConf.Search)

	nm.dns.mu.Lock()
	nm.dns.namespaces = slices.Clone(ns)
	nm.dns.namespaceListFailed = namespaceListErr != nil
	nm.dns.mu.Unlock()

	plog.G(ctx).Debugf("Listing namespace %s services...", nm.cfg.WorkloadNamespace)
	nm.dns.dnsConfig = &dns.Config{
		Config:           relovConf,
		Ns:               slices.Clone(ns),
		Services:         []v1.Service{},
		ResolverServices: nm.listServicesForHosts(ctx, ns),
		TunName:          nm.device.tunName,
		Hosts:            nm.dns.extraHost,
		Lock:             nm.cfg.Lock,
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

// ExtendSearchDomains adds only Kubernetes Service search suffixes for known namespaces.
// Existing search entries and their order are preserved; the first namespaced Service
// suffix determines the cluster's Service suffix, with the standard suffix as fallback.
func ExtendSearchDomains(search []string, namespaces []string) []string {
	result := slices.Clone(search)
	seen := sets.New[string](result...)
	serviceSuffix := "svc.cluster.local"
	for _, entry := range search {
		parts := strings.SplitN(entry, ".", 2)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "svc.") {
			serviceSuffix = parts[1]
			break
		}
	}
	for _, namespace := range namespaces {
		if namespace == "" {
			continue
		}
		candidate := namespace + "." + serviceSuffix
		if !seen.Has(candidate) {
			seen.Insert(candidate)
			result = append(result, candidate)
		}
	}
	return result
}
