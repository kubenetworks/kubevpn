//go:build integration

package handler

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func requireServiceHostsRecord(t *testing.T, serviceIP string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		content, err := os.ReadFile("/etc/hosts")
		if err == nil {
			for _, line := range strings.Split(string(content), "\n") {
				fields := strings.Fields(line)
				if strings.Contains(line, config.HostsKeyword) && len(fields) >= 2 && fields[0] == serviceIP && fields[1] == "details" {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			dumpDNSResolverDiagnostics(t)
			t.Fatalf("missing KubeVPN hosts record for details -> %s: %v", serviceIP, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func dumpDNSResolverDiagnostics(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		output, err := exec.Command("resolvectl", "status").CombinedOutput()
		t.Logf("resolvectl status (err=%v):\n%s", err, output)
	}
	content, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Logf("read hosts: %v", err)
		return
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.Contains(line, config.HostsKeyword) {
			t.Logf("managed hosts: %s", line)
		}
	}
}

func shortDomainEndpoint(t *testing.T, serviceIP string) string {
	requireServiceHostsRecord(t, serviceIP)
	return "http://details:9080/health"
}
