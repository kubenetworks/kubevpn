package network

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
	"google.golang.org/grpc"
	"google.golang.org/grpc/stats"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	kubevpndns "github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/xds"
)

func newRouteWatcherRuntime(t *testing.T, clientset *fake.Clientset, namespaces []string) (context.Context, *Runtime, string) {
	return newRouteWatcherRuntimeWithStats(t, clientset, namespaces, nil)
}

func newRouteWatcherRuntimeWithStats(t *testing.T, clientset *fake.Clientset, namespaces []string, statsHandler stats.Handler) (context.Context, *Runtime, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	server, err := xds.NewTunConfigServer(ctx, clientset, "kubevpn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	var serverOptions []grpc.ServerOption
	if statsHandler != nil {
		serverOptions = append(serverOptions, grpc.StatsHandler(statsHandler))
	}
	grpcServer := grpc.NewServer(serverOptions...)
	rpc.RegisterTunConfigServiceServer(grpcServer, server)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	forwarder, _ := transportForwardServer(t, map[int]string{config.PortXDS: listener.Addr().String()})
	nm := transportManager(t, forwarder.URL)
	nm.cfg.ManagerNamespace = "kubevpn"
	nm.cfg.WorkloadNamespace = "kubevpn"
	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm.dns.dnsConfig = &kubevpndns.Config{
		Config:            &miekgdns.ClientConfig{},
		Ns:                slices.Clone(namespaces),
		WorkloadNamespace: nm.cfg.WorkloadNamespace,
		Lock:              &sync.Mutex{},
		HostsFile:         hostsPath,
	}
	generation, err := nm.transport.prepareTransport(ctx, transportPF)
	if err != nil {
		t.Fatal(err)
	}
	if !nm.transport.publishTransport(generation) {
		t.Fatal("failed to publish test transport")
	}
	return ctx, nm, hostsPath
}

func startRouteWatcherForNamespace(ctx context.Context, nm *Runtime, namespace string) (context.CancelFunc, <-chan struct{}) {
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		nm.watchNamespaceRoutes(watchCtx, namespace)
	}()
	return cancel, done
}

func routeWatcherServiceCount(nm *Runtime, namespace, name, clusterIP string) int {
	nm.dns.dnsConfig.Lock.Lock()
	defer nm.dns.dnsConfig.Lock.Unlock()
	count := 0
	for _, service := range nm.dns.dnsConfig.Services {
		if service.Namespace == namespace && service.Name == name && (clusterIP == "" || service.Spec.ClusterIP == clusterIP) {
			count++
		}
	}
	return count
}

func awaitRouteWatcherService(t *testing.T, nm *Runtime, namespace, name, clusterIP string, want int) {
	t.Helper()
	awaitWatcher(t, 5*time.Second, "Service "+namespace+"/"+name, func() bool {
		return routeWatcherServiceCount(nm, namespace, name, clusterIP) == want
	})
}

func routeWatcherHostIP(t *testing.T, hostsPath, domain string) string {
	t.Helper()
	content, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == domain && strings.Contains(line, config.HostsKeyword) {
			return fields[0]
		}
	}
	return ""
}

func awaitRouteWatcherHostIP(t *testing.T, hostsPath, domain, want string) {
	t.Helper()
	awaitWatcher(t, 5*time.Second, "managed hosts entry "+domain, func() bool {
		return routeWatcherHostIP(t, hostsPath, domain) == want
	})
}

func TestIntegrationRouteWatchersPreserveMultipleNamespaces(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn-traffic-manager", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	ctx, nm, hostsPath := newRouteWatcherRuntime(t, clientset, []string{"kubevpn", "default"})
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var workers sync.WaitGroup
	for _, namespace := range []string{"kubevpn", "default"} {
		workers.Add(1)
		go func(namespace string) {
			defer workers.Done()
			nm.watchNamespaceRoutes(watchCtx, namespace)
		}(namespace)
	}
	defer func() { cancel(); workers.Wait() }()

	for {
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		nm.dns.dnsConfig.Lock.Unlock()
		byNamespace := map[string]string{}
		for _, service := range services {
			byNamespace[service.Namespace] = service.Name
		}
		if byNamespace["kubevpn"] == "kubevpn-traffic-manager" && byNamespace["default"] == "details" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("namespace Services did not arrive: %+v", byNamespace)
		case <-time.After(10 * time.Millisecond):
		}
	}

	content, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	foundDetails := false
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "10.96.0.100" && fields[1] == "details.default" {
			foundDetails = true
			break
		}
	}
	if !foundDetails {
		t.Fatalf("qualified default/details did not reach the temporary hosts file: %s", content)
	}
}

func TestIntegrationRouteWatcherCancellationAndReconnectPreserveSibling(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	monitor := newNamespaceStreamMonitor()
	ctx, nm, hostsPath := newRouteWatcherRuntimeWithStats(t, clientset, []string{"kubevpn", "default"}, monitor)
	cancelTarget, targetDone := startRouteWatcherForNamespace(ctx, nm, "kubevpn")
	cancelSibling, siblingDone := startRouteWatcherForNamespace(ctx, nm, "default")
	defer func() {
		cancelTarget()
		cancelSibling()
		<-targetDone
		<-siblingDone
	}()
	awaitRouteWatcherService(t, nm, "kubevpn", "manager", "10.96.0.50", 1)
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)

	// Phase 1: cancel only kubevpn. The default stream remains subscribed and
	// continues to publish new snapshots/deltas and real temporary hosts rows.
	cancelTarget()
	select {
	case <-targetDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled namespace watcher did not stop")
	}
	awaitWatcher(t, 5*time.Second, "cancelled stream termination", func() bool {
		return monitor.activeStreams("kubevpn") == 0 && monitor.activeStreams("default") == 1
	})
	if _, err := clientset.CoreV1().Services("default").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "sibling-after-cancel", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitRouteWatcherService(t, nm, "default", "sibling-after-cancel", "10.96.0.101", 1)
	awaitRouteWatcherHostIP(t, hostsPath, "sibling-after-cancel.default", "10.96.0.101")

	// Phase 2: change only the disconnected namespace, then reconnect it. Its new
	// snapshot replaces manager with replacement without clearing either default row.
	if err := clientset.CoreV1().Services("kubevpn").Delete(ctx, "manager", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Services("kubevpn").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: "kubevpn"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.51"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cancelTarget, targetDone = startRouteWatcherForNamespace(ctx, nm, "kubevpn")
	awaitRouteWatcherService(t, nm, "kubevpn", "replacement", "10.96.0.51", 1)
	awaitRouteWatcherService(t, nm, "kubevpn", "manager", "", 0)
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)
	awaitRouteWatcherService(t, nm, "default", "sibling-after-cancel", "10.96.0.101", 1)
	awaitRouteWatcherHostIP(t, hostsPath, "details.default", "10.96.0.100")
	awaitRouteWatcherHostIP(t, hostsPath, "manager.kubevpn", "")
}

func TestIntegrationRouteWatcherForbiddenNamespacePreservesHealthySibling(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "forbidden", UID: "uid-forbidden"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: "forbidden"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.200"}},
	)
	clientset.Fake.PrependReactor("list", "services", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		if action.GetNamespace() == "forbidden" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "denied", nil)
		}
		return false, nil, nil
	})
	ctx, nm, hostsPath := newRouteWatcherRuntime(t, clientset, []string{"forbidden", "default"})
	cancelHealthy, healthyDone := startRouteWatcherForNamespace(ctx, nm, "default")
	defer func() {
		cancelHealthy()
		<-healthyDone
	}()
	var version int64
	forbiddenDone := make(chan error, 1)
	go func() {
		forbiddenDone <- nm.doWatchNamespaceRoutes(ctx, &version, "forbidden")
	}()
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)
	select {
	case err := <-forbiddenDone:
		if !errors.Is(err, errRouteDiscoveryDisabled) {
			t.Fatalf("forbidden namespace error = %v, want errRouteDiscoveryDisabled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forbidden namespace did not report disabled discovery")
	}
	if _, err := clientset.CoreV1().Services("default").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "healthy-after-forbidden", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitRouteWatcherService(t, nm, "default", "healthy-after-forbidden", "10.96.0.101", 1)
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)
	awaitRouteWatcherService(t, nm, "forbidden", "denied", "", 0)
	awaitRouteWatcherHostIP(t, hostsPath, "healthy-after-forbidden.default", "10.96.0.101")
	select {
	case <-healthyDone:
		t.Fatal("forbidden namespace stopped its healthy sibling")
	default:
	}
}

func TestIntegrationRouteWatchersWorkloadDeletionDoesNotTransferBareName(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	ctx, nm, hostsPath := newRouteWatcherRuntime(t, clientset, []string{"kubevpn", "default"})
	cancelWorkload, workloadDone := startRouteWatcherForNamespace(ctx, nm, "kubevpn")
	cancelDefault, defaultDone := startRouteWatcherForNamespace(ctx, nm, "default")
	defer func() {
		cancelWorkload()
		cancelDefault()
		<-workloadDone
		<-defaultDone
	}()
	awaitRouteWatcherService(t, nm, "kubevpn", "details", "10.96.0.50", 1)
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)
	awaitRouteWatcherHostIP(t, hostsPath, "details", "10.96.0.50")
	awaitRouteWatcherHostIP(t, hostsPath, "details.default", "10.96.0.100")

	if err := clientset.CoreV1().Services("kubevpn").Delete(ctx, "details", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitRouteWatcherService(t, nm, "kubevpn", "details", "", 0)
	awaitRouteWatcherService(t, nm, "default", "details", "10.96.0.100", 1)
	awaitRouteWatcherHostIP(t, hostsPath, "details", "")
	awaitRouteWatcherHostIP(t, hostsPath, "details.default", "10.96.0.100")
	content, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "10.96.0.50") {
		t.Fatalf("higher-priority Service deletion left its stale hosts address: %s", content)
	}
}
