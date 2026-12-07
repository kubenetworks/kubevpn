//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func requireServiceHostsRecord(t *testing.T, serviceIP, domain string, dumpFailureDiagnostics func()) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for {
		content, err := os.ReadFile("/etc/hosts")
		if err == nil {
			for _, line := range strings.Split(string(content), "\n") {
				fields := strings.Fields(line)
				if strings.Contains(line, config.HostsKeyword) && len(fields) >= 2 && fields[0] == serviceIP && fields[1] == domain {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			dumpDNSResolverDiagnostics(t)
			if dumpFailureDiagnostics != nil {
				dumpFailureDiagnostics()
			}
			t.Fatalf("missing KubeVPN hosts record for %s -> %s: %v", domain, serviceIP, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func dumpDNSResolverDiagnostics(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "resolvectl", "status").CombinedOutput()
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

func shortDomainEndpoint(t *testing.T, serviceIP string, dumpFailureDiagnostics func()) string {
	requireServiceHostsRecord(t, serviceIP, "details", dumpFailureDiagnostics)
	return "http://details:9080/health"
}

func activeWorkloadNamespace(t *testing.T) string {
	t.Helper()
	output, err := exec.Command("kubevpn", "status", "-o", "json").Output()
	if err != nil {
		t.Fatalf("read active workload namespace: %v", err)
	}
	var statuses connStatus
	if err := json.Unmarshal(output, &statuses); err != nil {
		t.Fatalf("decode status while reading workload namespace: %v", err)
	}
	for _, connection := range statuses.List {
		if connection != nil && connection.Status == "connected" {
			return connection.Namespace
		}
	}
	t.Fatal("no connected session while checking bare-name namespace")
	return ""
}
