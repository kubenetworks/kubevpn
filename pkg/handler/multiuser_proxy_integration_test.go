//go:build integration

package handler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmd "k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
)

func execKubevpnAs(home string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubevpn", args...)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"KUBECONFIG="+clientcmd.RecommendedHomeFile,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubevpn %v with HOME=%s: %w", args, home, err)
	}
	return nil
}

func runKubevpnAs(t *testing.T, home string, args ...string) {
	t.Helper()
	if err := execKubevpnAs(home, args...); err != nil {
		t.Fatal(err)
	}
}

func startUserHTTPServer(t *testing.T, address, body string) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("listen on %s: %v", address, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	server := &http.Server{Handler: mux}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Errorf("close HTTP server %s: %v", address, err)
		}
	})
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve HTTP on %s: %v", address, err)
		}
	}()
}

func proxyRules(t *testing.T, u *ut) []*controlplane.Rule {
	t.Helper()
	cm, err := u.clientset.CoreV1().ConfigMaps(u.namespace).Get(
		context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var virtuals []controlplane.Virtual
	if err = yaml.Unmarshal([]byte(cm.Data[config.KeyEnvoy]), &virtuals); err != nil {
		t.Fatal(err)
	}
	var rules []*controlplane.Rule
	for _, virtual := range virtuals {
		if virtual.UID == "deployments.apps.reviews" {
			rules = append(rules, virtual.Rules...)
		}
	}
	return rules
}

func proxyOwnerIDs(t *testing.T, u *ut) []string {
	t.Helper()
	rules := proxyRules(t, u)
	owners := make([]string, 0, len(rules))
	for _, rule := range rules {
		owners = append(owners, rule.OwnerID)
	}
	sort.Strings(owners)
	return owners
}

func proxyOwnerIDForHeader(t *testing.T, u *ut, key, value string) string {
	t.Helper()
	var ownerID string
	var found bool
	for _, rule := range proxyRules(t, u) {
		if rule.Headers[key] != value {
			continue
		}
		if found {
			t.Fatalf("multiple rules match header %s=%s", key, value)
		}
		found = true
		ownerID = rule.OwnerID
	}
	if !found || ownerID == "" {
		t.Fatalf("rule matching header %s=%s has no OwnerID", key, value)
	}
	return ownerID
}

func newMultiUserTestHome(t *testing.T) string {
	t.Helper()
	// The macOS CI TMPDIR is inside the workspace. A test-name-based TempDir
	// makes the daemon's Unix socket exceed Darwin's sockaddr_un path limit,
	// so the detached daemon exits before writing its PID. These homes only
	// hold daemon state and are not container bind-mount roots, so keep them
	// short and independent of TMPDIR.
	home, err := os.MkdirTemp("/tmp", "kv-multiuser-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func (u *ut) multiUserProxyRoutes(t *testing.T) {
	// A targeted -run filter selects this subtest without running init first.
	if u.clientset == nil {
		u.init(t)
	}

	homeA, homeB := newMultiUserTestHome(t), newMultiUserTestHome(t)
	t.Cleanup(func() {
		for _, home := range []string{homeA, homeB} {
			if err := execKubevpnAs(home, "disconnect", "--all"); err != nil {
				t.Errorf("cleanup HOME=%s: %v", home, err)
			}
		}
	})
	runKubevpnAs(t, homeA, "connect", "--debug")
	runKubevpnAs(t, homeB, "connect", "--debug")

	const aliceLocal = `{"status":"alice local"}`
	const bobLocal = `{"status":"bob local"}`
	startUserHTTPServer(t, "127.0.0.1:19080", aliceLocal)
	startUserHTTPServer(t, "127.0.0.1:29080", bobLocal)
	runKubevpnAs(t, homeA, "proxy", "deployments/reviews", "--headers", "env=alice", "--portmap", "9080:19080")
	runKubevpnAs(t, homeB, "proxy", "deployments/reviews", "--headers", "env=bob", "--portmap", "9080:29080")

	owners := proxyOwnerIDs(t, u)
	if len(owners) != 2 || owners[0] == "" || owners[1] == "" || owners[0] == owners[1] {
		t.Fatalf("OwnerIDs = %v, want two non-empty distinct users", owners)
	}
	bobOwnerID := proxyOwnerIDForHeader(t, u, "env", "bob")

	endpoint := fmt.Sprintf("http://reviews.%s.svc.cluster.local:9080/health", u.namespace)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "alice"}, aliceLocal)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, bobLocal)
	u.meshHealthChecker(t, endpoint, nil, remote)

	runKubevpnAs(t, homeA, "leave", "deployments/reviews")
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, bobLocal)
	u.meshHealthChecker(t, endpoint, nil, remote)

	owners = proxyOwnerIDs(t, u)
	if len(owners) != 1 || owners[0] != bobOwnerID {
		t.Fatalf("OwnerIDs after Alice leaves = %v, want only Bob OwnerID %q", owners, bobOwnerID)
	}
}
