package dns

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// Exercise generation, persistence, deduplication and logging together, without
// opening the system hosts file, its inter-process lock, or OS resolver files.
func serviceHostsEnv(t *testing.T) (*Config, string, context.Context, *bytes.Buffer) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &Config{
		Lock:              &sync.Mutex{},
		TunName:           "test-services",
		WorkloadNamespace: "default",
	}
	c.readHosts = func() ([]byte, error) { return os.ReadFile(path) }
	c.writeHosts = func(content string) error {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		n, writeErr := file.WriteString(content)
		if writeErr == nil && n != len(content) {
			writeErr = io.ErrShortWrite
		}
		return errors.Join(writeErr, file.Close())
	}
	buf := &bytes.Buffer{}
	ctx := plog.WithLogger(context.Background(), plog.GetLoggerForServer(int32(logrus.DebugLevel), buf))
	return c, path, ctx, buf
}

func assertServiceHosts(t *testing.T, path string, domains ...string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, domain := range domains {
		count := 0
		for _, line := range strings.Split(string(content), "\n") {
			if lineHasDomain(line, domain) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s occurs in %d hosts lines: %s", domain, count, content)
		}
	}
}

func assertManagedHostAbsent(t *testing.T, path, tunName, domain string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		if lineHasDomain(line, domain) && strings.Contains(line, tunName) && strings.Contains(line, config.HostsKeyword) {
			t.Fatalf("%s remains in managed hosts: %s", domain, content)
		}
	}
}

func managedServiceHostIP(t *testing.T, path, domain string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && lineHasDomain(line, domain) && strings.Contains(line, config.HostsKeyword) {
			return fields[0]
		}
	}
	return ""
}

func TestIntegrationServiceHostsScopeBareNamesToWorkloadNamespace(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.WorkloadNamespace = "kubevpn"
	c.Ns = []string{"kubevpn", "default"}

	c.UpdateServices(ctx, "kubevpn", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.50"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})

	if got := managedServiceHostIP(t, path, "details"); got != "10.96.0.50" {
		t.Fatalf("bare details IP = %q, want workload IP 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.kubevpn"); got != "10.96.0.50" {
		t.Fatalf("details.kubevpn IP = %q, want 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.default"); got != "10.96.0.100" {
		t.Fatalf("details.default IP = %q, want 10.96.0.100", got)
	}

	// Removing the workload Service removes the bare name. It must not silently
	// transfer bare details to default/details.
	c.UpdateServices(ctx, "kubevpn", nil)
	assertManagedHostAbsent(t, path, c.TunName, "details")
	assertManagedHostAbsent(t, path, c.TunName, "details.kubevpn")
	if got := managedServiceHostIP(t, path, "details.default"); got != "10.96.0.100" {
		t.Fatalf("qualified default Service was not preserved: IP %q", got)
	}
}

func TestIntegration_UpdateServicesHostsLifecycle(t *testing.T) {
	c, path, ctx, logs := serviceHostsEnv(t)
	n, err := c.AddServiceNameToHosts(ctx, Entry{IP: "10.1.0.1", Domain: "extra"})
	if err != nil || n != 1 {
		t.Fatalf("initial hosts = %d, %v", n, err)
	}
	services := []corev1.Service{svc("web", "10.96.0.1"), svc("headless", "None"), svc("kubernetes", "10.96.0.2")}
	c.UpdateServices(ctx, "default", services)
	assertServiceHosts(t, path, "localhost", "extra", "web", "web.default")
	if !strings.Contains(logs.String(), "Reconciled 3 managed hosts entries") {
		t.Errorf("missing reconciled managed-entry count: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "3 services") {
		t.Errorf("missing input service count: %s", logs.String())
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := c.writeHosts
	writes := 0
	c.writeHosts = func(content string) error {
		writes++
		return write(content)
	}
	logs.Reset()
	c.UpdateServices(ctx, "default", services)
	c.writeHosts = write
	if writes != 0 {
		t.Errorf("unchanged snapshot rewrote hosts %d times", writes)
	}
	if strings.Contains(logs.String(), "info:") {
		t.Errorf("unchanged snapshot reported a successful write: %s", logs.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("unchanged snapshot modified hosts:\nbefore: %q\nafter:  %q", before, after)
	}
	assertServiceHosts(t, path, "extra", "web", "web.default")

	// A delta replaces the namespace's Service set and removes stale managed rows.
	logs.Reset()
	c.UpdateServices(ctx, "default", []corev1.Service{svc("later", "10.96.0.3")})
	assertServiceHosts(t, path, "localhost", "later", "later.default", "extra")
	assertManagedHostAbsent(t, path, c.TunName, "web")
	assertManagedHostAbsent(t, path, c.TunName, "web.default")
	if len(c.Services) != 1 || c.Services[0].Name != "later" {
		t.Fatalf("service set not replaced: %v", c.Services)
	}
	if !strings.Contains(logs.String(), "Reconciled 3 managed hosts entries") {
		t.Errorf("delta reconciliation missing: %s", logs.String())
	}
	logs.Reset()
	c.UpdateServices(ctx, "default", nil)
	assertServiceHosts(t, path, "localhost", "extra")
	assertManagedHostAbsent(t, path, c.TunName, "later")
	assertManagedHostAbsent(t, path, c.TunName, "later.default")
	if !strings.Contains(logs.String(), "Reconciled 1 managed hosts entries") {
		t.Errorf("delete reconciliation did not report the managed ExtraDomain row: %s", logs.String())
	}
}

func TestIntegrationUpdateServicesReconcilesOwnedHosts(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Ns = []string{"kubevpn", "default"}
	otherDevice := "10.96.0.250 other-device # For dev other-tun " + config.HostsKeyword
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n192.0.2.10 user-owned\n"+otherDevice+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}})
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if strings.Contains(text, "10.96.0.100") || !strings.Contains(text, "10.96.0.101") {
		t.Fatalf("ClusterIP update left a stale hosts address: %s", text)
	}
	if !strings.Contains(text, "192.0.2.10 user-owned") || !strings.Contains(text, "127.0.0.1 localhost") {
		t.Fatalf("reconciliation removed unrelated hosts rows: %s", text)
	}
	if !strings.Contains(text, otherDevice) {
		t.Fatalf("reconciliation removed another TUN's managed row: %s", text)
	}

	c.UpdateServices(ctx, "default", nil)
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		if lineHasDomain(line, "details") && strings.Contains(line, config.HostsKeyword) {
			t.Fatalf("deleted Service remains in managed hosts: %s", content)
		}
	}
	if !strings.Contains(string(content), otherDevice) || !strings.Contains(string(content), "192.0.2.10 user-owned") {
		t.Fatalf("deleting a Service removed unrelated hosts rows: %s", content)
	}
}

func TestIntegrationHostsFileRealIOAndMissingFile(t *testing.T) {
	ctx := context.Background()
	t.Run("real replacement lock and cleanup use temporary file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n192.0.2.10 user-owned\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := &Config{Lock: &sync.Mutex{}, TunName: "test-hosts-file", HostsFile: path}
		n, err := c.AddServiceNameToHosts(ctx, Entry{IP: "10.96.0.10", Domain: "details"})
		if err != nil || n != 1 {
			t.Fatalf("real HostsFile reconciliation = %d, %v", n, err)
		}
		assertServiceHosts(t, path, "localhost", "user-owned", "details")
		if err := c.removeHosts(); err != nil {
			t.Fatalf("real HostsFile cleanup: %v", err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(content), "\n") {
			if lineHasDomain(line, "details") {
				t.Fatalf("cleanup left managed hosts entry: %s", content)
			}
		}
		assertServiceHosts(t, path, "localhost", "user-owned")
	})

	t.Run("missing HostsFile is not recreated", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing-hosts")
		c := &Config{Lock: &sync.Mutex{}, TunName: "test-hosts-file", HostsFile: path}
		if _, err := c.AddServiceNameToHosts(ctx, Entry{IP: "10.96.0.10", Domain: "details"}); err == nil {
			t.Fatal("missing HostsFile reconciliation succeeded; previous open error was not preserved")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing HostsFile was recreated or returned an unexpected stat error: %v", err)
		}
	})

	t.Run("delete between read and replacement is not recreated", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := &Config{Lock: &sync.Mutex{}, TunName: "test-hosts-file", HostsFile: path}
		c.readHosts = func() ([]byte, error) {
			content, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if err = os.Remove(path); err != nil {
				return nil, err
			}
			return content, nil
		}
		if _, err := c.AddServiceNameToHosts(ctx, Entry{IP: "10.96.0.10", Domain: "details"}); err == nil {
			t.Fatal("replacement succeeded after the hosts file was deleted")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deleted HostsFile was recreated or returned an unexpected stat error: %v", err)
		}
	})
}

func TestIntegrationUpdateServicesExternalNameFailurePreservesManagedHosts(t *testing.T) {
	c, path, ctx, logs := serviceHostsEnv(t)
	lookupErr := errors.New("injected transient ExternalName lookup failure")
	lookups := 0
	c.HowToGetExternalName = func(string) (string, error) {
		lookups++
		switch lookups {
		case 1:
			return "192.0.2.10", nil
		case 2:
			return "", lookupErr
		default:
			return "192.0.2.11", nil
		}
	}
	services := []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "external", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ExternalName: "external.example.test"},
	}}
	c.UpdateServices(ctx, "default", services)
	beforeContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeHosts := slices.Clone(c.Hosts)
	if !slices.Contains(beforeHosts, Entry{IP: "192.0.2.10", Domain: "external"}) {
		t.Fatalf("initial ExternalName hosts entry was not cached: %v", beforeHosts)
	}

	logs.Reset()
	c.UpdateServices(ctx, "default", services)
	afterContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterContent, beforeContent) {
		t.Fatalf("transient lookup failure changed managed hosts:\nbefore %s\nafter  %s", beforeContent, afterContent)
	}
	if !slices.Equal(c.Hosts, beforeHosts) {
		t.Fatalf("transient lookup failure changed cached Hosts: got %v, want %v", c.Hosts, beforeHosts)
	}
	if !strings.Contains(logs.String(), lookupErr.Error()) {
		t.Fatalf("real ExternalName resolution error was not logged: %s", logs.String())
	}

	c.UpdateServices(ctx, "default", services)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "192.0.2.11") || strings.Contains(string(content), "192.0.2.10") {
		t.Fatalf("later snapshot did not retry ExternalName resolution: %s", content)
	}
}

func TestIntegrationRemoveHostsDeleteBetweenReadAndWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	c := &Config{Lock: &sync.Mutex{}, TunName: "test-cleanup", HostsFile: path}
	managed := "10.96.0.10 details " + fmt.Sprintf(config.HostsDeviceKeyword, c.TunName) + "\n"
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"+managed), 0o600); err != nil {
		t.Fatal(err)
	}
	readCalled := false
	c.readHosts = func() ([]byte, error) {
		readCalled = true
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
		return content, nil
	}
	err := c.removeHosts()
	if !readCalled {
		t.Fatal("cleanup did not use its read phase; delete-between-read/write was not exercised")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup deletion returned %v, want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cleanup recreated a deleted hosts file or returned an unexpected error: %v", statErr)
	}
}

func TestIntegrationRemoveHostsUsesPairedHooksWithoutTouchingHostsPath(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	if _, err := c.AddServiceNameToHosts(ctx, Entry{IP: "10.96.0.10", Domain: "details"}); err != nil {
		t.Fatal(err)
	}
	unrelatedPath := filepath.Join(t.TempDir(), "hosts")
	unrelatedContent := []byte("192.0.2.200 do-not-touch\n")
	if err := os.WriteFile(unrelatedPath, unrelatedContent, 0o600); err != nil {
		t.Fatal(err)
	}
	// The hooks own path, while HostsFile is a sentinel for any accidental path
	// based lock/write. Production never installs these private hooks.
	c.HostsFile = unrelatedPath
	if err := c.removeHosts(); err != nil {
		t.Fatalf("paired-hook cleanup failed: %v", err)
	}
	assertServiceHosts(t, path, "localhost")
	assertManagedHostAbsent(t, path, c.TunName, "details")
	content, err := os.ReadFile(unrelatedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, unrelatedContent) {
		t.Fatalf("paired-hook cleanup touched HostsFile instead of its writer: got %q, want %q", content, unrelatedContent)
	}
}

func TestIntegrationUpdateServicesKeepsResolverServicesHostsOnly(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Ns = []string{"default", "other"}
	c.ResolverServices = []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "reviews", Namespace: "other"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.200"}},
	}
	if _, err := c.AddServiceNameToHosts(ctx); err != nil {
		t.Fatal(err)
	}
	assertServiceHosts(t, path, "details", "details.default", "reviews.other")

	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "ratings", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}})
	if len(c.Services) != 1 || c.Services[0].Namespace != "default" || c.Services[0].Name != "ratings" {
		t.Fatalf("hosts-only ResolverServices leaked into live Services: %+v", c.Services)
	}
	assertServiceHosts(t, path, "ratings", "ratings.default", "reviews.other")
	assertManagedHostAbsent(t, path, c.TunName, "details")
	assertManagedHostAbsent(t, path, c.TunName, "details.default")
}

func TestIntegrationUpdateServicesNamespaceIsolation(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Ns = []string{"kubevpn", "default"}

	c.UpdateServices(ctx, "kubevpn", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "kubevpn-traffic-manager", Namespace: "kubevpn"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.50"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})
	assertServiceHosts(t, path, "kubevpn-traffic-manager.kubevpn", "details", "details.default")

	// An empty snapshot from kubevpn replaces only kubevpn. It must not erase default/details.
	c.UpdateServices(ctx, "kubevpn", nil)
	if len(c.Services) != 1 || c.Services[0].Namespace != "default" || c.Services[0].Name != "details" {
		t.Fatalf("one namespace snapshot replaced the global Service set: %+v", c.Services)
	}
	assertServiceHosts(t, path, "details", "details.default")
	assertManagedHostAbsent(t, path, c.TunName, "kubevpn-traffic-manager.kubevpn")
}

func TestIntegrationHostsPreferWorkloadNamespaceForDuplicateServiceNames(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.WorkloadNamespace = "kubevpn"
	c.Ns = []string{"kubevpn", "default"}
	c.ResolverServices = []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
	}

	n, err := c.AddServiceNameToHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("bare and qualified Service names must produce three hosts entries, got %d", n)
	}
	if got := managedServiceHostIP(t, path, "details"); got != "10.96.0.50" {
		t.Fatalf("bare details IP = %q, want 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.kubevpn"); got != "10.96.0.50" {
		t.Fatalf("details.kubevpn IP = %q, want 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.default"); got != "10.96.0.100" {
		t.Fatalf("details.default IP = %q, want 10.96.0.100", got)
	}
}

func TestIntegration_UpdateServicesHostsFailureRecovery(t *testing.T) {
	for _, failure := range []string{"open", "canceled-write", "canceled-parent"} {
		t.Run(failure, func(t *testing.T) {
			c, path, ctx, logs := serviceHostsEnv(t)
			write := c.writeHosts
			services := []corev1.Service{svc("web", "10.96.0.1")}
			switch failure {
			case "open":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "canceled-write":
				c.writeHosts = func(string) error { return context.Canceled }
			case "canceled-parent":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				c.UpdateServices(canceled, "default", services)
			}
			if failure != "canceled-parent" {
				c.UpdateServices(ctx, "default", services)
			}
			if strings.Contains(logs.String(), "info:") {
				t.Errorf("failed/canceled update reported success: %s", logs.String())
			}
			if failure == "open" && !strings.Contains(logs.String(), "error:") {
				t.Errorf("missing write error: %s", logs.String())
			}
			// Recover with the real file writer; bookkeeping alone must not suppress a retry.
			if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
				t.Fatal(err)
			}
			c.writeHosts = write
			logs.Reset()
			c.UpdateServices(ctx, "default", services)
			assertServiceHosts(t, path, "localhost", "web", "web.default")
			if !strings.Contains(logs.String(), "Reconciled 2 managed hosts entries") {
				t.Errorf("recovery success missing: %s", logs.String())
			}
		})
	}
}
