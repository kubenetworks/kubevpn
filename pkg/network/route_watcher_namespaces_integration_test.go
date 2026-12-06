package network

import (
	"context"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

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
		Config:    &miekgdns.ClientConfig{},
		Ns:        slices.Clone(namespaces),
		Lock:      &sync.Mutex{},
		HostsFile: hostsPath,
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
		if len(fields) >= 2 && fields[0] == "10.96.0.100" && fields[1] == "details" {
			foundDetails = true
			break
		}
	}
	if !foundDetails {
		t.Fatalf("default/details did not reach the temporary hosts file: %s", content)
	}
}
