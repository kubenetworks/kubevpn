//go:build integration

package handler

import (
	"context"
	"fmt"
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

func runKubevpnAs(t *testing.T, home string, args ...string) {
	t.Helper()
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
		t.Fatalf("kubevpn %v with HOME=%s: %v", args, home, err)
	}
}

func startUserHTTPServer(t *testing.T, address, body string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	go func() {
		if err := http.ListenAndServe(address, mux); err != nil {
			panic(err)
		}
	}()
}

func proxyOwnerIDs(t *testing.T, u *ut) []string {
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
	var owners []string
	for _, virtual := range virtuals {
		if virtual.UID != "deployments.apps.reviews" {
			continue
		}
		for _, rule := range virtual.Rules {
			owners = append(owners, rule.OwnerID)
		}
	}
	sort.Strings(owners)
	return owners
}

func (u *ut) multiUserProxyRoutes(t *testing.T) {
	// A targeted -run filter selects this subtest without running init first.
	if u.clientset == nil {
		u.init(t)
	}

	homeA, homeB := t.TempDir(), t.TempDir()
	runKubevpnAs(t, homeA, "connect", "--debug")
	runKubevpnAs(t, homeB, "connect", "--debug")
	t.Cleanup(func() {
		runKubevpnAs(t, homeA, "disconnect")
		runKubevpnAs(t, homeB, "disconnect")
	})

	const aliceLocal = `{"status":"alice local"}`
	const bobLocal = `{"status":"bob local"}`
	startUserHTTPServer(t, "127.0.0.1:19080", aliceLocal)
	startUserHTTPServer(t, "127.0.0.1:29080", bobLocal)
	runKubevpnAs(t, homeA, "proxy", "deployments/reviews", "--headers", "env=alice", "--portmap", "9080:19080")
	runKubevpnAs(t, homeB, "proxy", "deployments/reviews", "--headers", "env=bob", "--portmap", "9080:29080")

	owners := proxyOwnerIDs(t, u)
	if len(owners) != 2 || owners[0] == owners[1] {
		t.Fatalf("OwnerIDs = %v, want two distinct users", owners)
	}

	endpoint := fmt.Sprintf("http://reviews.%s.svc.cluster.local:9080/health", u.namespace)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "alice"}, aliceLocal)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, bobLocal)
	u.meshHealthChecker(t, endpoint, nil, remote)

	runKubevpnAs(t, homeA, "leave", "deployments/reviews")
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, bobLocal)
	u.meshHealthChecker(t, endpoint, nil, remote)

	owners = proxyOwnerIDs(t, u)
	if len(owners) != 1 {
		t.Fatalf("OwnerIDs after Alice leaves = %v, want only Bob", owners)
	}
}
