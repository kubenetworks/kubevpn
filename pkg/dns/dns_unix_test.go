//go:build darwin

package dns

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSetupCancelDNS_EmptyServers verifies macOS DNS setup/teardown does not panic when the pod
// resolv.conf yielded no nameserver (Servers is empty) — previously Servers[0] was dereferenced
// unconditionally. Guards the empty-servers fix so macOS matches Linux/Windows.
func TestSetupCancelDNS_EmptyServers(t *testing.T) {
	c := &Config{
		Config: &miekgdns.ClientConfig{Servers: nil, Search: []string{"default.svc.cluster.local"}},
		Lock:   &sync.Mutex{},
	}
	// Neither of these should panic; they should return quickly via the empty-servers guard.
	if err := c.SetupDNS(context.Background()); err != nil {
		t.Fatalf("SetupDNS with empty servers returned error: %v", err)
	}
	c.CancelDNS()
}

func TestUsingResolverSerializesNamespaceUpdateSnapshot(t *testing.T) {
	oldServices := []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}}}
	c := &Config{
		Config:   &miekgdns.ClientConfig{Servers: []string{"10.96.0.53"}, Search: []string{"default.svc.cluster.local"}},
		Ns:       []string{"default"},
		Services: oldServices,
		Lock:     &sync.Mutex{},
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	c.beforeResolverGeneration = func() {
		close(entered)
		<-release
	}
	var gotSearch, gotNamespaces []string
	var gotServices []corev1.Service
	c.applyResolverSnapshot = func(_ context.Context, search, namespaces []string, services []corev1.Service) {
		gotSearch = slices.Clone(search)
		gotNamespaces = slices.Clone(namespaces)
		gotServices = slices.Clone(services)
	}
	done := make(chan struct{})
	go func() {
		c.usingResolver(context.Background())
		close(done)
	}()
	<-entered

	updatedDuringGeneration := c.Lock.TryLock()
	if updatedDuringGeneration {
		c.Config.Search = []string{"other.svc.cluster.local"}
		c.Ns = []string{"other"}
		c.Services = []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Name: "reviews", Namespace: "other"}}}
		c.Lock.Unlock()
	}
	close(release)
	<-done

	if updatedDuringGeneration {
		t.Error("namespace update acquired the live lock during resolver generation/application")
	}
	if !slices.Equal(gotSearch, []string{"default.svc.cluster.local"}) ||
		!slices.Equal(gotNamespaces, []string{"default"}) ||
		!reflect.DeepEqual(gotServices, oldServices) {
		t.Fatalf("resolver used a mixed live snapshot: search=%v namespaces=%v services=%v", gotSearch, gotNamespaces, gotServices)
	}
}

func TestIntegrationUpdateServicesAndNamespacesSerializeCandidatePublication(t *testing.T) {
	c, _, ctx, _ := serviceHostsEnv(t)
	c.Config = &miekgdns.ClientConfig{Servers: []string{"10.96.0.53"}, Search: []string{"default.svc.cluster.local"}}
	c.Ns = []string{"default"}
	liveReady := make(chan struct{})
	releaseLive := make(chan struct{})
	c.beforeApplyResolvers = func() {
		close(liveReady)
		<-releaseLive
	}
	type application struct {
		search     []string
		namespaces []string
		services   []corev1.Service
	}
	var mu sync.Mutex
	var applications []application
	c.applyResolverSnapshot = func(_ context.Context, search, namespaces []string, services []corev1.Service) {
		mu.Lock()
		applications = append(applications, application{
			search:     slices.Clone(search),
			namespaces: slices.Clone(namespaces),
			services:   slices.Clone(services),
		})
		mu.Unlock()
	}
	liveDone := make(chan struct{})
	go func() {
		c.UpdateServices(ctx, "default", []corev1.Service{{
			ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
		}})
		close(liveDone)
	}()
	<-liveReady

	newNamespaces := []string{"other", "default"}
	newSearch := []string{"other.svc.cluster.local", "default.svc.cluster.local"}
	candidateDone := make(chan error, 1)
	go func() {
		candidateDone <- c.UpdateNamespaces(ctx, newNamespaces, newSearch)
	}()
	select {
	case err := <-candidateDone:
		if err != nil {
			t.Fatalf("public UpdateNamespaces failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("candidate SetupDNS deadlocked against the live namespace lock")
	}

	mu.Lock()
	candidateApplications := slices.Clone(applications)
	mu.Unlock()
	if len(candidateApplications) != 1 ||
		!slices.Equal(candidateApplications[0].search, newSearch) ||
		!slices.Equal(candidateApplications[0].namespaces, newNamespaces) {
		t.Fatalf("candidate SetupDNS did not apply its complete snapshot: %+v", candidateApplications)
	}
	close(releaseLive)
	select {
	case <-liveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("older live Service application did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(applications) != 2 {
		t.Fatalf("resolver applications = %d, want candidate then live: %+v", len(applications), applications)
	}
	olderLive := applications[1]
	if !slices.Equal(olderLive.search, newSearch) || !slices.Equal(olderLive.namespaces, newNamespaces) {
		t.Fatalf("older live application overwrote published candidate state: %+v", olderLive)
	}
	if len(olderLive.services) != 1 || olderLive.services[0].Name != "details" || olderLive.services[0].Namespace != "default" {
		t.Fatalf("older live application lost its Service snapshot: %+v", olderLive.services)
	}
}

func TestGetResolversWithExtendedSearchDomains(t *testing.T) {
	// Test that getResolvers correctly handles the extended search domain list
	// that includes cross-namespace search domains.

	// Simulate what network.ExtendSearchDomains produces
	searchList := []string{
		"kubevpn.svc.cluster.local",
		"svc.cluster.local",
		"default.svc.cluster.local",
		"test.svc.cluster.local",
	}
	nsList := []string{"kubevpn", "default", "test"}
	services := []corev1.Service{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "reviews",
				Namespace: "default",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "details",
				Namespace: "test",
			},
		},
	}

	resolvers := getResolvers(searchList, nsList, services)

	// Verify that all search domains have corresponding resolver files
	wantDomains := []string{
		"kubevpn.svc.cluster.local",
		"svc.cluster.local",
		"default.svc.cluster.local",
		"test.svc.cluster.local",
	}

	for _, want := range wantDomains {
		found := false
		wantFile := "/etc/resolver/" + want
		for _, got := range resolvers {
			if got == wantFile {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected resolver file for domain %q, got %v", want, resolvers)
		}
	}
}

func TestToStringWithSearchDomains(t *testing.T) {
	// Test that toString correctly includes search domains in the output
	config := miekgdns.ClientConfig{
		Servers: []string{"10.96.0.10"},
		Search:  []string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"},
		Port:    "53",
		Ndots:   5,
		Timeout: 5,
	}

	result := toString(config)

	// Verify search line is present
	if !contains(result, "search kubevpn.svc.cluster.local default.svc.cluster.local") {
		t.Errorf("toString output missing search domains: %q", result)
	}

	// Verify nameserver line is present
	if !contains(result, "nameserver 10.96.0.10") {
		t.Errorf("toString output missing nameserver: %q", result)
	}

	// Verify options lines are present
	if !contains(result, "options ndots:5") {
		t.Errorf("toString output missing ndots option: %q", result)
	}
	if !contains(result, "options timeout:5") {
		t.Errorf("toString output missing timeout option: %q", result)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && indexOf(s, substr) != -1
}

func indexOf(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		match := true
		for j := 0; j < len(substr); j++ {
			if s[i+j] != substr[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func TestAddServiceNameToHosts_ResolverServices(t *testing.T) {
	var capturedContent string
	c := &Config{
		ResolverServices: []corev1.Service{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "details",
					Namespace: "default",
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.101.222.55",
				},
			},
		},
		Services: []corev1.Service{},
		Lock:     &sync.Mutex{},
		TunName:  "tun0",
		readHosts: func() ([]byte, error) {
			return []byte{}, nil
		},
		writeHosts: func(content string) error {
			capturedContent = content
			return nil
		},
	}

	n, err := c.AddServiceNameToHosts(context.Background())
	if err != nil {
		t.Fatalf("AddServiceNameToHosts failed: %v", err)
	}
	if n != 1 {
		t.Errorf("AddServiceNameToHosts returned %d, expected 1", n)
	}
	if !contains(capturedContent, "10.101.222.55") {
		t.Errorf("captured content missing IP 10.101.222.55: %q", capturedContent)
	}
	if !contains(capturedContent, "details") {
		t.Errorf("captured content missing domain 'details': %q", capturedContent)
	}
}
