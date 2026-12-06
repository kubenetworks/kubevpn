package network

import (
	"context"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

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
	nm.startNamespaceWatchers(watchCtx, recoveredNamespaces)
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

	// UpdateNamespaces publishes its candidate priority before reconciling. Waiting
	// for that candidate while the Runtime remains degraded proves the first apply
	// failed, rather than allowing the retry to pass without exercising the error.
	for {
		nm.dns.dnsConfig.Lock.Lock()
		candidateNamespaces := slices.Clone(nm.dns.dnsConfig.Ns)
		nm.dns.dnsConfig.Lock.Unlock()
		_, failed := nm.namespaceSnapshot()
		if failed && slices.Equal(candidateNamespaces, []string{"kubevpn", "default"}) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("DNS update failure was not attempted: namespaces=%v failed=%v", candidateNamespaces, failed)
		case <-time.After(10 * time.Millisecond):
		}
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
