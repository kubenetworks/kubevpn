package network

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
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
		nm.retryNamespaceDiscovery(watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	for {
		namespaces, failed := nm.namespaceSnapshot()
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		search := slices.Clone(nm.dns.dnsConfig.Config.Search)
		nm.dns.dnsConfig.Lock.Unlock()
		if !failed && slices.Equal(namespaces, []string{"kubevpn", "default"}) && slices.Contains(search, "default.svc.cluster.local") {
			found := false
			for _, service := range services {
				if service.Namespace == "default" && service.Name == "details" {
					found = true
				}
			}
			if found {
				break
			}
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
	nm.startNamespaceWatchers(watchCtx, recoveredNamespaces, false)
	nm.dns.mu.RLock()
	watchingNamespaces := make(map[string]struct{}, len(nm.dns.watchingNamespaces))
	for namespace := range nm.dns.watchingNamespaces {
		watchingNamespaces[namespace] = struct{}{}
	}
	nm.dns.mu.RUnlock()
	if len(watchingNamespaces) != 2 {
		t.Fatalf("duplicate or missing namespace watchers: %v", watchingNamespaces)
	}
	for _, namespace := range recoveredNamespaces {
		if _, ok := watchingNamespaces[namespace]; !ok {
			t.Fatalf("namespace %q has no watcher: %v", namespace, watchingNamespaces)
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
		nm.retryNamespaceDiscovery(watchCtx)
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
	)
	ctx, nm, _ := newRouteWatcherRuntime(t, clientset, []string{""})
	nm.cfg.Clientset = clientset
	nm.cfg.WorkloadNamespace = ""
	nm.dns.namespaces = []string{""}
	nm.dns.namespaceListFailed = true
	nm.dns.watchingNamespaces = make(map[string]struct{})

	watchCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		nm.retryNamespaceDiscovery(watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	var namespaces []string
	for {
		var failed bool
		namespaces, failed = nm.namespaceSnapshot()
		if !failed {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("empty workload namespace did not recover: namespaces=%v", namespaces)
		case <-time.After(10 * time.Millisecond):
		}
	}
	want := []string{"default", "kubevpn"}
	if !slices.Equal(namespaces, want) {
		t.Fatalf("recovery published an empty workload namespace: got %v, want %v", namespaces, want)
	}
	nm.dns.dnsConfig.Lock.Lock()
	appliedNamespaces := slices.Clone(nm.dns.dnsConfig.Ns)
	nm.dns.dnsConfig.Lock.Unlock()
	if !slices.Equal(appliedNamespaces, want) {
		t.Fatalf("DNS config retained an empty recovered namespace: got %v, want %v", appliedNamespaces, want)
	}
	nm.dns.mu.RLock()
	defer nm.dns.mu.RUnlock()
	if _, exists := nm.dns.watchingNamespaces[""]; exists {
		t.Fatalf("recovery admitted an empty namespace watcher: %v", nm.dns.watchingNamespaces)
	}
	for _, namespace := range want {
		if _, exists := nm.dns.watchingNamespaces[namespace]; !exists {
			t.Fatalf("recovered namespace %q has no watcher: %v", namespace, nm.dns.watchingNamespaces)
		}
	}
}
