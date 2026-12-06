package dns

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	miekgdns "github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestIntegrationUpdateNamespacesPlatformFailureRestoresPreviousState(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Config = &miekgdns.ClientConfig{
		Servers: []string{"10.96.0.53"},
		Search:  []string{"default.svc.cluster.local"},
	}
	c.Ns = []string{"default"}
	c.ResolverServices = []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
	}
	if _, err := c.AddServiceNameToHosts(ctx); err != nil {
		t.Fatal(err)
	}
	// Keep an entry that is not derived from the current Service set so the test
	// verifies exact Hosts restoration, not merely equivalent reconciliation.
	// Seed it in both cache and file: rollback must restore this complete snapshot.
	c.Hosts = append(c.Hosts, Entry{IP: "192.0.2.1", Domain: "cached-only"})
	if _, err := c.reconcileHostEntries(c.Hosts); err != nil {
		t.Fatal(err)
	}
	oldNamespaces := slices.Clone(c.Ns)
	oldSearch := slices.Clone(c.Config.Search)
	oldHosts := cloneEntries(c.Hosts)
	oldResolverServices := cloneServices(c.ResolverServices)
	oldServices := cloneServices(c.Services)
	oldContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	platformErr := errors.New("injected candidate platform failure")
	platformRollbackErr := errors.New("injected platform rollback failure")
	var setupSearches [][]string
	setupDNS := func(_ context.Context, config *Config) error {
		setupSearches = append(setupSearches, slices.Clone(config.Config.Search))
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read hosts during platform setup: %v", readErr)
		}
		if len(setupSearches) == 1 {
			if !strings.Contains(string(content), "10.96.0.50") {
				t.Errorf("candidate platform setup ran before candidate hosts: %s", content)
			}
			return platformErr
		}
		// The previous hosts must be restored before old platform DNS is reapplied.
		if !strings.Contains(string(content), "10.96.0.100") || strings.Contains(string(content), "10.96.0.50") {
			t.Errorf("platform rollback ran before hosts rollback: %s", content)
		}
		return platformRollbackErr
	}

	err = c.updateNamespaces(ctx,
		[]string{"kubevpn", "default"},
		[]string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"},
		setupDNS,
	)
	if !errors.Is(err, platformErr) || !errors.Is(err, platformRollbackErr) {
		t.Fatalf("platform failure did not preserve and join both errors: %v", err)
	}
	if !slices.Equal(c.Ns, oldNamespaces) {
		t.Fatalf("candidate namespaces survived rollback: got %v, want %v", c.Ns, oldNamespaces)
	}
	if !slices.Equal(c.Config.Search, oldSearch) {
		t.Fatalf("candidate search survived rollback: got %v, want %v", c.Config.Search, oldSearch)
	}
	if !slices.Equal(c.Hosts, oldHosts) {
		t.Fatalf("candidate hosts survived rollback: got %v, want %v", c.Hosts, oldHosts)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(content, oldContent) {
		t.Fatalf("hosts file was not restored:\n got %s\nwant %s", content, oldContent)
	}
	if !reflect.DeepEqual(c.ResolverServices, oldResolverServices) || !reflect.DeepEqual(c.Services, oldServices) {
		t.Fatalf("namespace rollback changed Service state: Services=%v ResolverServices=%v", c.Services, c.ResolverServices)
	}
	if len(setupSearches) != 2 || !slices.Equal(setupSearches[1], oldSearch) {
		t.Fatalf("old platform DNS was not reapplied: %v", setupSearches)
	}
}

func TestIntegrationUpdateNamespacesRollbackUsesExactExternalNameSnapshot(t *testing.T) {
	for _, test := range []struct {
		name        string
		rollbackIP  string
		rollbackErr error
	}{
		{name: "lookup changes", rollbackIP: "192.0.2.12"},
		{name: "lookup fails", rollbackErr: errors.New("injected rollback lookup failure")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, path, ctx, _ := serviceHostsEnv(t)
			c.Config = &miekgdns.ClientConfig{Servers: []string{"10.96.0.53"}, Search: []string{"default.svc.cluster.local"}}
			c.Ns = []string{"default"}
			c.ResolverServices = []corev1.Service{{
				ObjectMeta: metav1.ObjectMeta{Name: "external", Namespace: "default"},
				Spec:       corev1.ServiceSpec{ExternalName: "external.example.test"},
			}}
			lookups := 0
			c.HowToGetExternalName = func(string) (string, error) {
				lookups++
				switch lookups {
				case 1:
					return "192.0.2.10", nil
				case 2:
					return "192.0.2.11", nil
				default:
					return test.rollbackIP, test.rollbackErr
				}
			}
			if _, err := c.AddServiceNameToHosts(ctx); err != nil {
				t.Fatal(err)
			}
			oldContent, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			oldHosts := cloneEntries(c.Hosts)
			platformErr := errors.New("injected candidate platform failure")
			setupCalls := 0
			err = c.updateNamespaces(ctx,
				[]string{"other", "default"},
				[]string{"other.svc.cluster.local", "default.svc.cluster.local"},
				func(context.Context, *Config) error {
					setupCalls++
					if setupCalls == 1 {
						return platformErr
					}
					return nil
				},
			)
			if !errors.Is(err, platformErr) {
				t.Fatalf("candidate platform error was not preserved: %v", err)
			}
			if lookups != 2 {
				t.Fatalf("rollback re-resolved ExternalName: lookups=%d, want 2", lookups)
			}
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !reflect.DeepEqual(content, oldContent) {
				t.Fatalf("rollback did not restore exact hosts bytes:\n got %s\nwant %s", content, oldContent)
			}
			if !slices.Equal(c.Hosts, oldHosts) {
				t.Fatalf("rollback did not restore cached Hosts: got %v, want %v", c.Hosts, oldHosts)
			}
		})
	}
}

func TestIntegrationUpdateNamespacesHostsFailureJoinsRollbackError(t *testing.T) {
	c, _, ctx, _ := serviceHostsEnv(t)
	c.Config = &miekgdns.ClientConfig{Search: []string{"default.svc.cluster.local"}}
	c.Ns = []string{"default"}
	c.ResolverServices = []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
	}
	if _, err := c.AddServiceNameToHosts(ctx); err != nil {
		t.Fatal(err)
	}
	oldNamespaces := slices.Clone(c.Ns)
	oldSearch := slices.Clone(c.Config.Search)
	oldHosts := cloneEntries(c.Hosts)

	hostsErr := errors.New("injected candidate hosts failure")
	hostsRollbackErr := errors.New("injected hosts rollback failure")
	writeHosts := c.writeHosts
	writes := 0
	c.writeHosts = func(content string) error {
		writes++
		if writes == 1 {
			// Simulate a write that reached the file before reporting an error.
			if err := writeHosts(content); err != nil {
				return err
			}
			return hostsErr
		}
		return hostsRollbackErr
	}

	err := c.updateNamespaces(ctx,
		[]string{"kubevpn", "default"},
		[]string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"},
		func(context.Context, *Config) error {
			t.Fatal("platform setup ran after hosts reconciliation failed")
			return nil
		},
	)
	if !errors.Is(err, hostsErr) || !errors.Is(err, hostsRollbackErr) {
		t.Fatalf("hosts failure did not preserve and join both errors: %v", err)
	}
	if writes != 2 {
		t.Fatalf("hosts rollback was not attempted: writes=%d", writes)
	}
	if !slices.Equal(c.Ns, oldNamespaces) || !slices.Equal(c.Config.Search, oldSearch) || !slices.Equal(c.Hosts, oldHosts) {
		t.Fatalf("failed hosts update published candidate state: Ns=%v Search=%v Hosts=%v", c.Ns, c.Config.Search, c.Hosts)
	}
}
