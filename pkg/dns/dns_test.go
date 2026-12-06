package dns

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

// lineHasDomain reports whether domain appears as a whole whitespace-delimited field
// in the given hosts-file line, compared case-insensitively. Hosts assertions use a
// field match so short domains cannot match the KubeVPN marker by substring.
func lineHasDomain(line, domain string) bool {
	for _, field := range strings.Fields(line) {
		if strings.EqualFold(field, domain) {
			return true
		}
	}
	return false
}

func TestEntryList2String(t *testing.T) {
	c := &Config{
		TunName: "tun0",
		Lock:    &sync.Mutex{},
	}

	entries := []Entry{
		{IP: "10.0.0.1", Domain: "my-service"},
		{IP: "10.0.0.2", Domain: "my-other-service"},
	}
	result := c.entryList2String(entries)

	// Each entry should produce a line with IP, domain, and the device keyword
	keyword := config.HostsKeyword
	if !strings.Contains(result, "10.0.0.1") {
		t.Error("result should contain IP 10.0.0.1")
	}
	if !strings.Contains(result, "my-service") {
		t.Error("result should contain domain my-service")
	}
	if !strings.Contains(result, "10.0.0.2") {
		t.Error("result should contain IP 10.0.0.2")
	}
	if !strings.Contains(result, "my-other-service") {
		t.Error("result should contain domain my-other-service")
	}
	if !strings.Contains(result, keyword) {
		t.Errorf("result should contain hosts keyword %q", keyword)
	}
	if !strings.Contains(result, "tun0") {
		t.Error("result should contain TUN device name")
	}
}

func TestEntryList2StringEmpty(t *testing.T) {
	c := &Config{
		TunName: "tun0",
		Lock:    &sync.Mutex{},
	}

	result := c.entryList2String(nil)
	if strings.TrimSpace(result) != "" {
		t.Errorf("empty entry list should produce empty string, got %q", result)
	}
}

func TestEntryList2StringDeviceKeyword(t *testing.T) {
	c := &Config{
		TunName: "utun5",
		Lock:    &sync.Mutex{},
	}

	entries := []Entry{{IP: "192.168.1.1", Domain: "test"}}
	result := c.entryList2String(entries)

	expected := "# For dev utun5 " + config.HostsKeyword
	if !strings.Contains(result, expected) {
		t.Errorf("result should contain device keyword %q, got:\n%s", expected, result)
	}
}

func TestEntryEquality(t *testing.T) {
	e1 := Entry{IP: "10.0.0.1", Domain: "svc-a"}
	e2 := Entry{IP: "10.0.0.1", Domain: "svc-a"}
	e3 := Entry{IP: "10.0.0.1", Domain: "svc-b"}
	e4 := Entry{IP: "10.0.0.2", Domain: "svc-a"}

	if e1 != e2 {
		t.Error("identical entries should be equal")
	}
	if e1 == e3 {
		t.Error("entries with different domains should not be equal")
	}
	if e1 == e4 {
		t.Error("entries with different IPs should not be equal")
	}
}

func TestEntryList2StringMultipleLines(t *testing.T) {
	c := &Config{
		TunName: "tun0",
		Lock:    &sync.Mutex{},
	}

	entries := []Entry{
		{IP: "10.0.0.1", Domain: "svc1"},
		{IP: "10.0.0.2", Domain: "svc2"},
		{IP: "10.0.0.3", Domain: "svc3"},
	}
	result := c.entryList2String(entries)

	// Each entry should be on its own line
	lines := strings.Split(strings.TrimSpace(result), "\n")
	if len(lines) != 3 {
		t.Errorf("expected 3 lines, got %d: %q", len(lines), result)
	}
}

func reconcileTestHosts(t *testing.T, c *Config, initial string, services []corev1.Service) (string, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	c.HostsFile = path
	if c.Lock == nil {
		c.Lock = &sync.Mutex{}
	}
	if c.TunName == "" {
		c.TunName = "test-tun"
	}
	n, err := c.reconcileHosts(services)
	if err != nil {
		t.Fatalf("reconcileHosts failed: %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content), n
}

func TestReconcileHostsSkipsKubernetes(t *testing.T) {
	c := &Config{}
	services := []corev1.Service{{Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.1"}}}
	services[0].Name = "kubernetes"
	content, n := reconcileTestHosts(t, c, "127.0.0.1 localhost\n", services)
	if n != 0 {
		t.Errorf("kubernetes-only reconciliation wrote %d managed entries", n)
	}
	if strings.Contains(content, "kubernetes") {
		t.Errorf("kubernetes service should be skipped: %s", content)
	}
}

func TestReconcileHostsAddsService(t *testing.T) {
	c := &Config{}
	services := []corev1.Service{{Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"}}}
	services[0].Name = "my-svc"
	content, n := reconcileTestHosts(t, c, "127.0.0.1 localhost\n", services)
	if n != 1 {
		t.Errorf("reconcileHosts returned %d, expected 1", n)
	}
	if !strings.Contains(content, "10.96.0.10") || !strings.Contains(content, "my-svc") {
		t.Errorf("expected my-svc managed entry, got %s", content)
	}
}

func TestReconcileHostsPreservesExtraDomains(t *testing.T) {
	c := &Config{extra: []Entry{{IP: "10.0.0.1", Domain: "existing"}}}
	content, n := reconcileTestHosts(t, c, "127.0.0.1 localhost\n", nil)
	if n != 1 {
		t.Errorf("ExtraDomain-only reconciliation returned %d, expected 1", n)
	}
	if !strings.Contains(content, "10.0.0.1") || !strings.Contains(content, "existing") {
		t.Errorf("ExtraDomain entry was not preserved: %s", content)
	}
}

func TestReconcileHostsEmptyInputIsNoOp(t *testing.T) {
	const initial = "127.0.0.1 localhost\n192.0.2.10 user-owned\n"
	c := &Config{}
	content, n := reconcileTestHosts(t, c, initial, nil)
	if n != 0 {
		t.Errorf("empty reconciliation returned %d, expected zero", n)
	}
	if content != initial {
		t.Errorf("empty reconciliation changed unrelated hosts: %q", content)
	}
}

func TestReconcileHostsSkipsNilIP(t *testing.T) {
	c := &Config{}
	services := []corev1.Service{{Spec: corev1.ServiceSpec{ClusterIP: ""}}}
	services[0].Name = "headless"
	content, n := reconcileTestHosts(t, c, "127.0.0.1 localhost\n", services)
	if n != 0 {
		t.Errorf("nil-IP reconciliation returned %d, expected zero", n)
	}
	if lineHasDomain(content, "headless") {
		t.Errorf("service with empty ClusterIP should be skipped: %s", content)
	}
}
