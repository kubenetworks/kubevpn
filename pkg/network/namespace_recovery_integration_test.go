package network

import (
	"bytes"
	"context"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/stats"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

type synchronizedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

type namespaceStreamMonitor struct {
	mu      sync.Mutex
	active  map[string]int
	streams map[*namespaceStreamState]struct{}
}

type namespaceStreamState struct {
	namespace string
	active    bool
}

type namespaceStreamStatsKey struct{}

func newNamespaceStreamMonitor() *namespaceStreamMonitor {
	return &namespaceStreamMonitor{active: make(map[string]int), streams: make(map[*namespaceStreamState]struct{})}
}

func (m *namespaceStreamMonitor) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	state := &namespaceStreamState{}
	m.mu.Lock()
	m.streams[state] = struct{}{}
	m.mu.Unlock()
	return context.WithValue(ctx, namespaceStreamStatsKey{}, state)
}

func (m *namespaceStreamMonitor) HandleRPC(ctx context.Context, rpcStats stats.RPCStats) {
	state, _ := ctx.Value(namespaceStreamStatsKey{}).(*namespaceStreamState)
	if state == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch value := rpcStats.(type) {
	case *stats.InPayload:
		request, ok := value.Payload.(*rpc.NamespaceRoutesRequest)
		if ok && !state.active {
			state.namespace = request.Namespace
			state.active = true
			m.active[state.namespace]++
		}
	case *stats.End:
		if state.active {
			m.active[state.namespace]--
			state.active = false
		}
		delete(m.streams, state)
	}
}

func (m *namespaceStreamMonitor) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (m *namespaceStreamMonitor) HandleConn(context.Context, stats.ConnStats) {}

func (m *namespaceStreamMonitor) activeStreams(namespace string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active[namespace]
}

func (m *namespaceStreamMonitor) singleActiveStream(namespace string) *namespaceStreamState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[namespace] != 1 {
		return nil
	}
	for state := range m.streams {
		if state.active && state.namespace == namespace {
			return state
		}
	}
	return nil
}

func (m *namespaceStreamMonitor) streamActive(state *namespaceStreamState) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.streams[state]
	return ok && state.active
}

func TestIntegrationNamespaceListRecovery(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	var calls atomic.Int32
	clientset.Fake.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if calls.Add(1) == 1 {
			return true, nil, apierrors.NewServiceUnavailable("injected namespace outage")
		}
		return false, nil, nil
	})
	ctx, nm, _ := newRouteWatcherRuntime(t, clientset, []string{"kubevpn"})
	nm.cfg.Clientset = clientset
	nm.dns.namespaces = []string{"kubevpn"}
	nm.dns.namespaceListFailed = true
	nm.dns.watchingNamespaces = map[string]struct{}{"kubevpn": {}}

	watchCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		nm.retryNamespaceDiscoveryWithWatcherContext(watchCtx, watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	for {
		namespaces, failed := nm.namespaceSnapshot()
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		search := slices.Clone(nm.dns.dnsConfig.Config.Search)
		nm.dns.dnsConfig.Lock.Unlock()
		recovered := !failed &&
			slices.Equal(namespaces, []string{"kubevpn", "default"}) &&
			slices.Contains(search, "kubevpn.svc.cluster.local") &&
			!slices.Contains(search, "default.svc.cluster.local")
		if runtime.GOOS != "windows" {
			found := false
			for _, service := range services {
				if service.Namespace == "default" && service.Name == "details" {
					found = true
				}
			}
			recovered = recovered && found
		}
		if recovered {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("namespace discovery did not recover: namespaces=%v failed=%v search=%v services=%v", namespaces, failed, search, services)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if calls.Load() < 2 {
		t.Fatalf("Namespace List was not retried, calls=%d", calls.Load())
	}
	recoveredCalls := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != recoveredCalls {
		t.Fatalf("namespace discovery kept polling after recovery: calls=%d, want %d", calls.Load(), recoveredCalls)
	}

	recoveredNamespaces, failed := nm.namespaceSnapshot()
	if failed {
		t.Fatal("namespace discovery remained degraded after recovery")
	}
	workers.Wait()
	if runtime.GOOS != "windows" {
		nm.startNamespaceWatchers(watchCtx, recoveredNamespaces, false)
	}
	nm.dns.mu.RLock()
	watchingNamespaces := make(map[string]struct{}, len(nm.dns.watchingNamespaces))
	for namespace := range nm.dns.watchingNamespaces {
		watchingNamespaces[namespace] = struct{}{}
	}
	nm.dns.mu.RUnlock()
	if runtime.GOOS == "windows" {
		_, watchingWorkload := watchingNamespaces["kubevpn"]
		_, watchingDefault := watchingNamespaces["default"]
		if len(watchingNamespaces) != 1 || !watchingWorkload || watchingDefault {
			t.Fatalf("Windows recovery added a duplicate or cross-namespace watcher: %v", watchingNamespaces)
		}
	} else {
		if len(watchingNamespaces) != 2 {
			t.Fatalf("duplicate or missing namespace watchers: %v", watchingNamespaces)
		}
		for _, namespace := range recoveredNamespaces {
			if _, ok := watchingNamespaces[namespace]; !ok {
				t.Fatalf("namespace %q has no watcher: %v", namespace, watchingNamespaces)
			}
		}
	}

	cancel()
	workers.Wait()
	stopped := make(chan struct{})
	go func() {
		nm.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not join namespace discovery workers")
	}
}

func TestIntegrationNamespaceRecoveryDrainsNamespacePages(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "z-target", UID: "uid-target"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "z-target"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	var calls atomic.Int32
	clientset.Fake.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		switch calls.Add(1) {
		case 1:
			return true, nil, apierrors.NewServiceUnavailable("injected namespace outage")
		case 2:
			return true, &corev1.NamespaceList{
				ListMeta: metav1.ListMeta{Continue: "page-2"},
				Items:    []corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "default"}}},
			}, nil
		case 3:
			return true, &corev1.NamespaceList{Items: []corev1.Namespace{
				{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn"}},
				{ObjectMeta: metav1.ObjectMeta{Name: ""}},
				{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "z-target"}},
			}}, nil
		default:
			return true, nil, apierrors.NewBadRequest("unexpected continuation token")
		}
	})
	ctx, nm, _ := newRouteWatcherRuntime(t, clientset, []string{"kubevpn"})
	nm.cfg.Clientset = clientset
	nm.dns.namespaces = []string{"kubevpn"}
	nm.dns.namespaceListFailed = true
	nm.dns.watchingNamespaces = map[string]struct{}{"kubevpn": {}}

	watchCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		nm.retryNamespaceDiscoveryWithWatcherContext(watchCtx, watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	wantNamespaces := []string{"kubevpn", "default", "z-target"}
	for {
		namespaces, failed := nm.namespaceSnapshot()
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		nm.dns.dnsConfig.Lock.Unlock()
		recovered := !failed && slices.Equal(namespaces, wantNamespaces)
		if runtime.GOOS != "windows" {
			foundTarget := false
			for _, service := range services {
				if service.Namespace == "z-target" && service.Name == "details" {
					foundTarget = true
				}
			}
			recovered = recovered && foundTarget
		}
		if recovered {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("later Namespace page was not recovered: namespaces=%v failed=%v services=%v calls=%d", namespaces, failed, services, calls.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("recovery did not drain exactly two successful pages after the initial failure: calls=%d", calls.Load())
	}
	workers.Wait()
	nm.dns.mu.RLock()
	watchingNamespaces := make(map[string]struct{}, len(nm.dns.watchingNamespaces))
	for namespace := range nm.dns.watchingNamespaces {
		watchingNamespaces[namespace] = struct{}{}
	}
	nm.dns.mu.RUnlock()
	if runtime.GOOS == "windows" {
		wantWatchers := map[string]struct{}{"kubevpn": {}}
		if !maps.Equal(watchingNamespaces, wantWatchers) {
			t.Fatalf("Windows recovery changed the workload-only watcher registry: got %v, want %v", watchingNamespaces, wantWatchers)
		}
	} else {
		if _, watchingTarget := watchingNamespaces["z-target"]; !watchingTarget {
			t.Fatal("later-page namespace was published without a route watcher")
		}
	}
	recoveredCalls := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != recoveredCalls {
		t.Fatalf("successful pagination became permanent polling: calls=%d, want %d", calls.Load(), recoveredCalls)
	}
}

func TestIntegrationNamespaceRecoveryRetriesDNSUpdate(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
	)
	var calls atomic.Int32
	clientset.Fake.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		calls.Add(1)
		return false, nil, nil
	})
	ctx, nm, hostsPath := newRouteWatcherRuntime(t, clientset, []string{"kubevpn"})
	nm.cfg.Clientset = clientset
	var output synchronizedBuffer
	logger := logrus.New()
	logger.SetOutput(&output)
	logger.SetLevel(logrus.DebugLevel)
	ctx = plog.WithLogger(ctx, logger)
	nm.dns.namespaces = []string{"kubevpn"}
	nm.dns.namespaceListFailed = true
	if err := os.Remove(hostsPath); err != nil {
		t.Fatal(err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		nm.retryNamespaceDiscoveryWithWatcherContext(watchCtx, watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	// Wait for the complete failed apply, then verify that neither the Runtime nor
	// dns.Config exposes the candidate state while recovery remains degraded.
	for !strings.Contains(output.String(), "Failed to apply recovered DNS namespaces") {
		select {
		case <-ctx.Done():
			t.Fatalf("DNS update failure was not attempted: %s", output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	namespaces, failed := nm.namespaceSnapshot()
	if !failed || !slices.Equal(namespaces, []string{"kubevpn"}) {
		t.Fatalf("failed apply changed Runtime namespaces: namespaces=%v failed=%v", namespaces, failed)
	}
	nm.dns.dnsConfig.Lock.Lock()
	appliedNamespaces := slices.Clone(nm.dns.dnsConfig.Ns)
	appliedSearch := slices.Clone(nm.dns.dnsConfig.Config.Search)
	nm.dns.dnsConfig.Lock.Unlock()
	if !slices.Equal(appliedNamespaces, []string{"kubevpn"}) {
		t.Fatalf("failed apply published candidate namespaces: %v", appliedNamespaces)
	}
	if len(appliedSearch) != 0 || slices.Contains(appliedSearch, "default.svc.cluster.local") {
		t.Fatalf("failed apply published candidate search domains: %v", appliedSearch)
	}
	if err := os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for {
		namespaces, failed := nm.namespaceSnapshot()
		if !failed && slices.Equal(namespaces, []string{"kubevpn", "default"}) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("DNS update failure was not retried: namespaces=%v failed=%v calls=%d", namespaces, failed, calls.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if calls.Load() < 2 {
		t.Fatalf("Namespace List was not repeated after DNS update failure: calls=%d", calls.Load())
	}
	cancel()
	workers.Wait()
}

func TestIntegrationNamespaceRecoveryReplacesEmptyWorkload(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "seed", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "headless", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone}},
	)
	monitor := newNamespaceStreamMonitor()
	ctx, nm, hostsPath := newRouteWatcherRuntimeWithStats(t, clientset, []string{""}, monitor)
	nm.cfg.Clientset = clientset
	nm.cfg.WorkloadNamespace = ""
	nm.dns.dnsConfig.WorkloadNamespace = ""
	nm.dns.dnsConfig.Config.Search = []string{"KUBEVPN.SVC.CLUSTER.LOCAL", "SVC.CLUSTER.LOCAL", "CLUSTER.LOCAL"}
	nm.dns.namespaces = []string{""}
	nm.dns.namespaceListFailed = true
	nm.dns.watchingNamespaces = make(map[string]struct{})

	watchCtx, cancel := context.WithCancel(ctx)
	nm.startNamespaceWatchers(watchCtx, []string{""}, true)
	defer func() {
		cancel()
		nm.Stop()
	}()

	countService := func(namespace, name string) int {
		nm.dns.dnsConfig.Lock.Lock()
		defer nm.dns.dnsConfig.Lock.Unlock()
		count := 0
		for _, service := range nm.dns.dnsConfig.Services {
			if service.Namespace == namespace && service.Name == name {
				count++
			}
		}
		return count
	}

	// Preserve the real legacy {"":{}} diagnostic startup before allowing recovery.
	var initialEmptyStream *namespaceStreamState
	for {
		streamReady := monitor.activeStreams("") == 1
		if runtime.GOOS == "windows" {
			initialEmptyStream = monitor.singleActiveStream("")
			streamReady = initialEmptyStream != nil
		}
		if streamReady && countService("default", "seed") == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("initial empty-namespace diagnostic stream did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	nm.dns.mu.RLock()
	_, emptyRegistered := nm.dns.watchingNamespaces[""]
	watcherCount := len(nm.dns.watchingNamespaces)
	nm.dns.mu.RUnlock()
	if !emptyRegistered || watcherCount != 1 {
		t.Fatalf("initial diagnostic registry is not {\"\":{}}: %v", nm.dns.watchingNamespaces)
	}
	nm.transport.startWatchWorker(watchCtx, func(retryCtx context.Context) {
		nm.retryNamespaceDiscoveryWithWatcherContext(retryCtx, watchCtx)
	})

	want := []string{"default", "kubevpn"}
	for {
		namespaces, failed := nm.namespaceSnapshot()
		nm.dns.dnsConfig.Lock.Lock()
		search := slices.Clone(nm.dns.dnsConfig.Config.Search)
		nm.dns.dnsConfig.Lock.Unlock()
		nm.dns.mu.RLock()
		_, emptyStillRegistered := nm.dns.watchingNamespaces[""]
		watchers := len(nm.dns.watchingNamespaces)
		nm.dns.mu.RUnlock()
		containsSearch := func(domain string) bool {
			for _, entry := range search {
				if strings.EqualFold(entry, domain) {
					return true
				}
			}
			return false
		}
		recovered := !failed && slices.Equal(namespaces, want) &&
			!containsSearch("default.svc.cluster.local") && !containsSearch("kubevpn.svc.cluster.local") &&
			containsSearch("svc.cluster.local") && containsSearch("cluster.local")
		if runtime.GOOS == "windows" {
			recovered = recovered && emptyStillRegistered && watchers == 1 && monitor.activeStreams("") == 1 && monitor.streamActive(initialEmptyStream) &&
				monitor.activeStreams("default") == 0 && monitor.activeStreams("kubevpn") == 0
		} else {
			recovered = recovered && !emptyStillRegistered && watchers == len(want) &&
				monitor.activeStreams("") == 0 && monitor.activeStreams("default") == 1 && monitor.activeStreams("kubevpn") == 1
		}
		if recovered {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("namespace recovery did not reach the expected watcher state: namespaces=%v failed=%v search=%v emptyRegistered=%v watchers=%d activeEmpty=%d activeDefault=%d activeKubevpn=%d", namespaces, failed, search, emptyStillRegistered, watchers, monitor.activeStreams(""), monitor.activeStreams("default"), monitor.activeStreams("kubevpn"))
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, namespace := range want {
		nm.dns.mu.RLock()
		_, watching := nm.dns.watchingNamespaces[namespace]
		nm.dns.mu.RUnlock()
		if runtime.GOOS == "windows" {
			if watching {
				t.Fatalf("Windows recovery started a watcher for namespace %q", namespace)
			}
		} else if !watching {
			t.Fatalf("recovered namespace %q has no watcher", namespace)
		}
	}

	if runtime.GOOS == "windows" {
		if count := countService("default", "seed"); count != 1 {
			t.Fatalf("Windows diagnostic stream lost its Service state during recovery: seed rows=%d", count)
		}
	} else {
		for countService("default", "seed") != 1 {
			select {
			case <-ctx.Done():
				t.Fatalf("empty Service bucket was not cleared through reconciliation: seed rows=%d", countService("default", "seed"))
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if count := countService("default", "headless"); count != 1 {
		t.Fatalf("headless Service state was not preserved during recovery: rows=%d", count)
	}
	for _, domain := range []string{"headless", "headless.default"} {
		if ip := routeWatcherHostIP(t, hostsPath, domain); ip != "" {
			t.Fatalf("headless Service unexpectedly produced hosts row %s -> %s", domain, ip)
		}
	}
	if _, err := clientset.CoreV1().Services("default").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "after-recovery", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for {
		nm.dns.dnsConfig.Lock.Lock()
		count := 0
		for _, service := range nm.dns.dnsConfig.Services {
			if service.Namespace == "default" && service.Name == "after-recovery" {
				count++
			}
		}
		nm.dns.dnsConfig.Lock.Unlock()
		if count == 1 {
			if runtime.GOOS == "windows" {
				nm.dns.mu.RLock()
				_, emptyRegistered := nm.dns.watchingNamespaces[""]
				watchers := len(nm.dns.watchingNamespaces)
				nm.dns.mu.RUnlock()
				if emptyRegistered && watchers == 1 && monitor.activeStreams("") == 1 && monitor.streamActive(initialEmptyStream) &&
					monitor.activeStreams("default") == 0 && monitor.activeStreams("kubevpn") == 0 {
					break
				}
			} else if monitor.activeStreams("") == 0 {
				break
			}
		}
		if count > 1 {
			t.Fatalf("post-recovery Service was published more than once: %d rows", count)
		}
		select {
		case <-ctx.Done():
			t.Fatal("post-recovery Service was not published by the expected watcher")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
