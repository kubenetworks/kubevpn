//go:build darwin

package dns

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/xds"
)

func cloneServiceSetsForTest(sets map[string]map[string]corev1.Service) map[string]map[string]corev1.Service {
	cloned := make(map[string]map[string]corev1.Service, len(sets))
	for namespace, services := range sets {
		cloned[namespace] = make(map[string]corev1.Service, len(services))
		for name, service := range services {
			cloned[namespace][name] = service
		}
	}
	return cloned
}

func darwinRecoverySeeds() []corev1.Service {
	return []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "legacy-svc", Namespace: "ghost"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.200"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "selected-svc", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	}
}

func newDarwinSeedRecoveryConfig(t *testing.T) (*Config, string, context.Context, []corev1.Service) {
	t.Helper()
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Config = &miekgdns.ClientConfig{}
	c.Ns = []string{""}
	c.ResolverServices = darwinRecoverySeeds()
	original := slices.Clone(c.ResolverServices)
	c.applyResolverSnapshot = func(context.Context, []string, []string, []corev1.Service) {}
	if _, err := c.AddServiceNameToHosts(ctx); err != nil {
		t.Fatal(err)
	}
	return c, path, ctx, original
}

func assertDarwinCandidateSeedsPruned(t *testing.T, c *Config) {
	t.Helper()
	if c.hostsOnlyServiceSets == nil {
		t.Fatal("successful recovery did not publish initialized hosts-only state")
	}
	if _, exists := c.hostsOnlyServiceSets["ghost"]; exists {
		t.Fatalf("deleted namespace survived successful recovery: %v", c.hostsOnlyServiceSets)
	}
	if _, ok := c.hostsOnlyServiceSets["default"]["selected-svc"]; !ok {
		t.Fatalf("selected namespace awaiting its live snapshot lost its seed: %v", c.hostsOnlyServiceSets)
	}
}

func assertDarwinFinalPrunedState(t *testing.T, c *Config, path string, original []corev1.Service) {
	t.Helper()
	assertDarwinCandidateSeedsPruned(t, c)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "legacy-svc") || strings.Contains(string(content), "10.96.0.200") {
		t.Fatalf("deleted namespace left a managed hosts row: %s", content)
	}
	if !strings.Contains(string(content), "selected-svc") || !strings.Contains(string(content), "10.96.0.100") {
		t.Fatalf("selected namespace seed did not remain in hosts: %s", content)
	}
	if len(c.serviceSets[""]) != 0 || len(c.Services) != 0 {
		t.Fatalf("empty live bucket was not cleared: serviceSets=%v Services=%v", c.serviceSets, c.Services)
	}
	if !reflect.DeepEqual(c.ResolverServices, original) {
		t.Fatalf("recovery mutated ResolverServices: got %v, want %v", c.ResolverServices, original)
	}
	for _, entry := range c.Hosts {
		if entry.Domain == "legacy-svc" {
			t.Fatalf("deleted namespace remains in cached Hosts: %v", c.Hosts)
		}
	}
}

func receiveEmptyNamespaceSnapshot(t *testing.T, ctx context.Context, clientset *fake.Clientset) []corev1.Service {
	t.Helper()
	server, err := xds.NewTunConfigServer(ctx, clientset, "kubevpn")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	grpcServer := grpc.NewServer()
	rpc.RegisterTunConfigServiceServer(grpcServer, server)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcServer.Serve(listener) }()
	defer grpcServer.Stop()
	conn, err := grpc.DialContext(ctx, listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stream, err := rpc.NewTunConfigServiceClient(conn).WatchNamespaceRoutes(ctx, &rpc.NamespaceRoutesRequest{Namespace: ""})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Snapshot || !snapshot.Enabled {
		t.Fatalf("unexpected empty-namespace snapshot: %+v", snapshot)
	}
	var liveServices []corev1.Service
	for _, record := range snapshot.UpsertedServices {
		service := corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: record.Name, Namespace: record.Namespace}}
		if len(record.ClusterIPs) > 0 {
			service.Spec.ClusterIP = record.ClusterIPs[0]
		}
		liveServices = append(liveServices, service)
	}
	return liveServices
}

func TestIntegrationDarwinNamespaceRecoveryPrunesDeletedHostsOnlySeeds(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ghost", UID: "uid-ghost"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "legacy-svc", Namespace: "ghost"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.200"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "selected-svc", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	c, path, ctx, _ := serviceHostsEnv(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	initialServices, err := clientset.CoreV1().Services(corev1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c.Config = &miekgdns.ClientConfig{Servers: []string{"10.96.0.53"}}
	var resolverApplications [][]corev1.Service
	c.applyResolverSnapshot = func(_ context.Context, _, _ []string, services []corev1.Service) {
		resolverApplications = append(resolverApplications, slices.Clone(services))
	}
	c.Ns = []string{""}
	c.ResolverServices = slices.Clone(initialServices.Items)
	if _, err = c.AddServiceNameToHosts(ctx); err != nil {
		t.Fatal(err)
	}
	originalResolverServices := slices.Clone(c.ResolverServices)

	liveServices := receiveEmptyNamespaceSnapshot(t, ctx, clientset)
	c.UpdateServices(ctx, "", liveServices)
	if len(resolverApplications) != 1 || len(resolverApplications[0]) != len(liveServices) {
		t.Fatalf("empty snapshot resolver application was not captured hermetically: %v", resolverApplications)
	}
	if _, ok := c.serviceSets[""]["legacy-svc"]; !ok {
		t.Fatalf("actual empty-stream snapshot did not initialize live state: %v", c.serviceSets)
	}
	if _, ok := c.hostsOnlyServiceSets["ghost"]["legacy-svc"]; !ok {
		t.Fatalf("real-namespace hosts-only seed was not initialized: %v", c.hostsOnlyServiceSets)
	}
	if _, ok := c.hostsOnlyServiceSets["default"]["selected-svc"]; !ok {
		t.Fatalf("selected-namespace hosts-only seed was not initialized: %v", c.hostsOnlyServiceSets)
	}
	beforeServiceSets := cloneServiceSetsForTest(c.serviceSets)
	beforeHostsOnly := cloneServiceSetsForTest(c.hostsOnlyServiceSets)
	beforeFailureContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err = clientset.CoreV1().Namespaces().Delete(ctx, "ghost", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	namespaces, err := clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var recovered []string
	for _, namespace := range namespaces.Items {
		if namespace.Name != "" {
			recovered = append(recovered, namespace.Name)
		}
	}
	slices.Sort(recovered)
	if !slices.Equal(recovered, []string{"default", "kubevpn"}) {
		t.Fatalf("unexpected recovered namespace set: %v", recovered)
	}
	search := []string{"default.svc.cluster.local", "kubevpn.svc.cluster.local"}

	platformErr := errors.New("injected candidate platform failure")
	setupCalls := 0
	err = c.updateNamespaces(ctx, recovered, search, func(context.Context, *Config) error {
		setupCalls++
		if setupCalls == 1 {
			return platformErr
		}
		return nil
	})
	if !errors.Is(err, platformErr) {
		t.Fatalf("candidate platform failure was not preserved: %v", err)
	}
	if !reflect.DeepEqual(c.hostsOnlyServiceSets, beforeHostsOnly) {
		t.Fatalf("failed candidate partially pruned live hosts-only state: got %v, want %v", c.hostsOnlyServiceSets, beforeHostsOnly)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(content, beforeFailureContent) {
		t.Fatalf("failed candidate did not restore hosts bytes:\n got %s\nwant %s", content, beforeFailureContent)
	}

	c.Config.Servers = nil
	if err = c.UpdateNamespaces(ctx, recovered, search); err != nil {
		t.Fatal(err)
	}
	if _, exists := c.hostsOnlyServiceSets["ghost"]; exists {
		t.Fatalf("deleted namespace survived successful recovery: %v", c.hostsOnlyServiceSets)
	}
	if _, ok := c.hostsOnlyServiceSets["default"]["selected-svc"]; !ok {
		t.Fatalf("selected namespace awaiting its live snapshot lost its seed: %v", c.hostsOnlyServiceSets)
	}
	if !reflect.DeepEqual(c.serviceSets, beforeServiceSets) {
		t.Fatalf("namespace transaction mutated live serviceSets: got %v, want %v", c.serviceSets, beforeServiceSets)
	}
	if !reflect.DeepEqual(c.ResolverServices, originalResolverServices) {
		t.Fatalf("namespace transaction mutated ResolverServices: got %v, want %v", c.ResolverServices, originalResolverServices)
	}

	// This is the existing successful-recovery cleanup after the empty watcher joins.
	c.UpdateServices(ctx, "", nil)
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "legacy-svc") || strings.Contains(string(content), "10.96.0.200") {
		t.Fatalf("deleted namespace left a managed hosts row: %s", content)
	}
	if !strings.Contains(string(content), "selected-svc") || !strings.Contains(string(content), "10.96.0.100") {
		t.Fatalf("selected namespace seed did not remain in hosts: %s", content)
	}
	if len(c.serviceSets[""]) != 0 || len(c.Services) != 0 {
		t.Fatalf("empty live bucket was not cleared: serviceSets=%v Services=%v", c.serviceSets, c.Services)
	}
	if _, ok := c.hostsOnlyServiceSets["default"]["selected-svc"]; !ok {
		t.Fatalf("final state lost selected hosts-only seed: %v", c.hostsOnlyServiceSets)
	}
	if !reflect.DeepEqual(c.ResolverServices, originalResolverServices) {
		t.Fatalf("final cleanup mutated ResolverServices: got %v, want %v", c.ResolverServices, originalResolverServices)
	}
	for _, entry := range c.Hosts {
		if entry.Domain == "legacy-svc" {
			t.Fatalf("deleted namespace remains in cached Hosts: %v", c.Hosts)
		}
	}
}

func TestIntegrationDarwinRecoveryBeforeSnapshotPrunesSeeds(t *testing.T) {
	c, path, ctx, original := newDarwinSeedRecoveryConfig(t)
	if c.serviceSets != nil || c.hostsOnlyServiceSets != nil {
		t.Fatal("pre-snapshot fixture unexpectedly initialized internal Service maps")
	}
	originalContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recovered := []string{"default", "kubevpn"}
	search := []string{"default.svc.cluster.local", "kubevpn.svc.cluster.local"}

	c.Config.Servers = []string{"10.96.0.53"}
	platformErr := errors.New("injected pre-snapshot platform failure")
	setupCalls := 0
	err = c.updateNamespaces(ctx, recovered, search, func(context.Context, *Config) error {
		setupCalls++
		if setupCalls == 1 {
			return platformErr
		}
		return nil
	})
	if !errors.Is(err, platformErr) {
		t.Fatalf("pre-snapshot candidate error was not preserved: %v", err)
	}
	if c.serviceSets != nil || c.hostsOnlyServiceSets != nil {
		t.Fatalf("failed pre-snapshot candidate published internal state: serviceSets=%v hostsOnly=%v", c.serviceSets, c.hostsOnlyServiceSets)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(content, originalContent) {
		t.Fatalf("pre-snapshot rollback did not restore hosts bytes:\n got %s\nwant %s", content, originalContent)
	}

	c.Config.Servers = nil
	if err = c.UpdateNamespaces(ctx, recovered, search); err != nil {
		t.Fatal(err)
	}
	assertDarwinCandidateSeedsPruned(t, c)
	if c.serviceSets != nil || len(c.Services) != 0 {
		t.Fatalf("pre-snapshot namespace publication mutated live Service state: serviceSets=%v Services=%v", c.serviceSets, c.Services)
	}
	c.UpdateServices(ctx, "", nil)
	assertDarwinFinalPrunedState(t, c, path, original)
}

func TestIntegrationDarwinLateSnapshotCannotReseedPrunedNamespaces(t *testing.T) {
	seeds := darwinRecoverySeeds()
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ghost", UID: "uid-ghost"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&seeds[0], &seeds[1],
	)
	c, path, ctx, original := newDarwinSeedRecoveryConfig(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := clientset.CoreV1().Namespaces().Delete(ctx, "ghost", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateNamespaces(ctx,
		[]string{"default", "kubevpn"},
		[]string{"default.svc.cluster.local", "kubevpn.svc.cluster.local"},
	); err != nil {
		t.Fatal(err)
	}

	// The actual empty-stream snapshot arrives after candidate publication but
	// before the existing retirement cleanup clears the live empty bucket.
	liveServices := receiveEmptyNamespaceSnapshot(t, ctx, clientset)
	c.UpdateServices(ctx, "", liveServices)
	assertDarwinCandidateSeedsPruned(t, c)
	if _, ok := c.serviceSets[""]["legacy-svc"]; !ok {
		t.Fatalf("late empty snapshot did not initialize live state: %v", c.serviceSets)
	}
	c.UpdateServices(ctx, "", nil)
	assertDarwinFinalPrunedState(t, c, path, original)
}
