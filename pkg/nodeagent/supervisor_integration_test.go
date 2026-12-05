package nodeagent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
)

const (
	envoyHelperProcessEnv = "KUBEVPN_TEST_NODEAGENT_ENVOY_HELPER"
	envoyHelperArgsEnv    = "KUBEVPN_TEST_NODEAGENT_ENVOY_ARGS"
)

func TestMain(m *testing.M) {
	if os.Getenv(envoyHelperProcessEnv) == "1" {
		file, err := os.OpenFile(os.Getenv(envoyHelperArgsEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		_, err = fmt.Fprintln(file, strings.Join(os.Args[1:], " "))
		_ = file.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	os.Exit(m.Run())
}

func TestSupervisorSync_NamespaceScopedLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("node-agent Envoy supervisors run on Linux nodes")
	}
	argsPath := installEnvoyHelperProcess(t)
	workloadUID := "deployments.apps.authors"
	nodeName := "minikube"
	defaultAttachment := controlplane.NodeAttachment{
		Namespace: "default", WorkloadUID: workloadUID, NodeName: nodeName,
		NodeID: controlplane.NodeBoundaryNodeID(workloadUID, nodeName), AgentListenerPort: 20008,
	}
	otherAttachment := defaultAttachment
	otherAttachment.Namespace = "sync-status"
	otherAttachment.AgentListenerPort = 20012

	for _, prefix := range []string{"deployments_apps_authors", "default_deployments_apps_authors", "sync-status_deployments_apps_authors"} {
		for _, extension := range []string{".yaml", ".log"} {
			path := filepath.Join("/tmp", "kubevpn-nodeagent-"+prefix+extension)
			_ = os.Remove(path)
			t.Cleanup(func() { _ = os.Remove(path) })
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	supervisor := newSupervisor()
	defer supervisor.Stop()
	if err := supervisor.Sync(ctx, "kubevpn-traffic-manager.kubevpn", []controlplane.NodeAttachment{defaultAttachment, otherAttachment}); err != nil {
		t.Fatal(err)
	}
	if len(supervisor.processes) != 2 {
		t.Fatalf("same workload on one node in two namespaces needs two Envoys, got %d", len(supervisor.processes))
	}

	invocations := waitForEnvoyInvocations(t, argsPath, 2)
	configPaths := make(map[string]string)
	baseIDs := make(map[string]string)
	for _, invocation := range invocations {
		args := strings.Fields(invocation)
		nodeID := envoyArgument(args, "--service-node")
		configPaths[nodeID] = envoyArgument(args, "-c")
		baseIDs[nodeID] = envoyArgument(args, "--base-id")
	}
	defaultNodeID := "default.deployments.apps.authors.nodes.minikube"
	otherNodeID := "sync-status.deployments.apps.authors.nodes.minikube"
	for nodeID, adminPort := range map[string]string{defaultNodeID: "25008", otherNodeID: "25012"} {
		configPath := configPaths[nodeID]
		if configPath == "" {
			t.Fatalf("missing Envoy start for %s: %v", nodeID, invocations)
		}
		config, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(config), "port_value: "+adminPort) {
			t.Fatalf("Envoy %s does not own admin port %s: %s", nodeID, adminPort, config)
		}
	}
	if configPaths[defaultNodeID] == configPaths[otherNodeID] {
		t.Fatalf("namespaces share Envoy bootstrap %q", configPaths[defaultNodeID])
	}
	if baseIDs[defaultNodeID] == baseIDs[otherNodeID] {
		t.Fatalf("namespaces share Envoy base-id %q", baseIDs[defaultNodeID])
	}
	for _, path := range []string{
		filepath.Join("/tmp", "kubevpn-nodeagent-default_deployments_apps_authors.log"),
		filepath.Join("/tmp", "kubevpn-nodeagent-sync-status_deployments_apps_authors.log"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("namespace-scoped Envoy log missing: %v", err)
		}
	}

	defaultProcess := supervisorProcessByNodeID(supervisor, defaultNodeID)
	otherProcess := supervisorProcessByNodeID(supervisor, otherNodeID)
	if defaultProcess == nil || otherProcess == nil {
		t.Fatal("started Envoy processes are not addressable by their xDS node IDs")
	}
	duplicateDefault := defaultAttachment
	duplicateDefault.PodUID = "another-origin-in-the-same-namespace"
	if err := supervisor.Sync(ctx, "kubevpn-traffic-manager.kubevpn", []controlplane.NodeAttachment{otherAttachment, duplicateDefault, defaultAttachment}); err != nil {
		t.Fatal(err)
	}
	if len(supervisor.processes) != 2 || supervisorProcessByNodeID(supervisor, defaultNodeID) != defaultProcess || supervisorProcessByNodeID(supervisor, otherNodeID) != otherProcess {
		t.Fatal("identical same-namespace attachments must reuse their existing Envoys")
	}
	if got := len(readEnvoyInvocations(t, argsPath)); got != 2 {
		t.Fatalf("same-namespace reconcile restarted Envoy: got %d starts, want 2", got)
	}

	if err := supervisor.Sync(ctx, "kubevpn-traffic-manager.kubevpn", []controlplane.NodeAttachment{defaultAttachment}); err != nil {
		t.Fatal(err)
	}
	if len(supervisor.processes) != 1 || supervisorProcessByNodeID(supervisor, defaultNodeID) != defaultProcess {
		t.Fatal("removing one namespace stopped or replaced the other namespace's Envoy")
	}
	if otherProcess.cmd.ProcessState == nil {
		t.Fatal("removed namespace's Envoy was not stopped")
	}
	if defaultProcess.cmd.ProcessState != nil {
		t.Fatal("retained namespace's Envoy exited unexpectedly")
	}

	supervisor.Stop()
	if len(supervisor.processes) != 0 || defaultProcess.cmd.ProcessState == nil {
		t.Fatal("Supervisor.Stop did not stop the remaining Envoy")
	}
}

func installEnvoyHelperProcess(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	name := "envoy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	target, err := os.OpenFile(filepath.Join(directory, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(target, source); err != nil {
		_ = target.Close()
		t.Fatal(err)
	}
	if err = target.Close(); err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(directory, "envoy-args.log")
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(envoyHelperProcessEnv, "1")
	t.Setenv(envoyHelperArgsEnv, argsPath)
	return argsPath
}

func waitForEnvoyInvocations(t *testing.T, path string, count int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := readEnvoyInvocations(t, path)
		if len(lines) >= count {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d Envoy starts, want %d: %v", len(lines), count, lines)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readEnvoyInvocations(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func envoyArgument(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func supervisorProcessByNodeID(supervisor *Supervisor, nodeID string) *envoyProcess {
	for _, process := range supervisor.processes {
		if envoyArgument(process.cmd.Args, "--service-node") == nodeID {
			return process
		}
	}
	return nil
}
