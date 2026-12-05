package cmds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestStatusCommandHasNoDaemonStartupPreRun(t *testing.T) {
	if cmd := CmdStatus(nil); cmd.PreRunE != nil {
		t.Fatal("status still starts daemons in PreRunE")
	}
	if cmd := cmdConnectionList(nil); cmd.PreRunE != nil {
		t.Fatal("connection list still starts daemons in PreRunE")
	}
}

func TestLogsAndRouteSearchHaveNoStartupPreRun(t *testing.T) {
	if CmdLogs(nil).PreRunE != nil {
		t.Fatal("logs has startup pre-run")
	}
	if CmdRouteSearch(nil).PreRunE != nil {
		t.Fatal("route search has startup pre-run")
	}
}

func TestRouteSearchRejectsInvalidIPLocally(t *testing.T) {
	cmd := CmdRouteSearch(nil)
	err := cmd.RunE(cmd, []string{"not-an-ip"})
	if err == nil || !strings.Contains(err.Error(), "invalid ip: not-an-ip") {
		t.Fatalf("route search error=%v, want local IP validation", err)
	}
}

func TestLogsCommandReadsLocalFilesWithoutDaemon(t *testing.T) {
	const helperEnv = "KUBEVPN_TEST_LOGS_COMMAND_HELPER"
	if os.Getenv(helperEnv) == "1" {
		cmd := CmdLogs(nil)
		cmd.SetArgs([]string{"--lines", "1", "--connection-id", "abc"})
		if err := cmd.Execute(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	dir := t.TempDir()
	logDir := filepath.Join(dir, config.HOME, config.Log)
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, config.UserLogFile), []byte("user-old\n[connID=abc] user-new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, config.SudoLogFile), []byte("root-old\n[connID=abc] root-new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLogsCommandReadsLocalFilesWithoutDaemon$")
	cmd.Env = append(os.Environ(), "HOME="+dir, "USERPROFILE="+dir, helperEnv+"=1", "KUBECONFIG="+filepath.Join(dir, "missing-kubeconfig"))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("logs command failed: %v\n%s", err, output)
	}
	got := string(output)
	for _, want := range []string{"[USER] [connID=abc] user-new\n", "[ROOT] [connID=abc] root-new\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("logs output=%q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "user-old") || strings.Contains(got, "root-old") {
		t.Fatalf("logs command ignored last-N lines: %q", got)
	}
	for _, name := range []string{config.PidPath, config.SudoPidPath, config.SockPath, config.SudoSockPath} {
		if _, err = os.Stat(filepath.Join(dir, config.HOME, config.Daemon, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("logs command created daemon artifact %s", name)
		}
	}
	for _, name := range []string{config.UserLogFile, config.SudoLogFile} {
		startupLog := strings.TrimSuffix(name, ".log") + ".startup.log"
		if _, err = os.Stat(filepath.Join(logDir, startupLog)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("logs command created daemon startup log %s", startupLog)
		}
	}
}

func useOfflineReadOnlyQuery(t *testing.T, primaryPath, legacyPath string) {
	t.Helper()
	oldClient, oldSnapshot := readOnlyDaemonClient, readOnlySnapshot
	provider := lifecyclestore.ReadOnlySnapshotProvider{PrimaryPath: primaryPath, LegacyPath: legacyPath}
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
		return nil, config.ErrDaemonNotRunning
	}
	readOnlySnapshot = provider.Snapshot
	t.Cleanup(func() {
		readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
	})
}

func runReadOnlyStatus(t *testing.T, format string) (string, error) {
	t.Helper()
	cmd := CmdStatus(nil)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	if err := cmd.Flags().Set("output", format); err != nil {
		t.Fatal(err)
	}
	err := cmd.RunE(cmd, nil)
	return output.String(), err
}

func runReadOnlyConnectionList(t *testing.T) (string, error) {
	t.Helper()
	cmd := cmdConnectionList(nil)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	err := cmd.RunE(cmd, nil)
	return output.String(), err
}

func TestOfflineStatusReadsLegacyWithoutMigration(t *testing.T) {
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "resources.yaml")
	legacyPath := filepath.Join(dir, "db")
	requestRaw, err := proto.Marshal(&rpc.ConnectRequest{
		ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Namespace: "workloads",
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyBytes, err := json.Marshal(map[string]any{
		"SchemaVersion": 1,
		"SecondaryConnect": []any{map[string]any{
			"RequestRaw": requestRaw, "ConnectionID": "conn-a", "ManagerNamespace": "kubevpn",
			"WorkloadNamespace": "workloads", "OriginKubeconfigPath": "/tmp/cluster-a-config",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(legacyPath, legacyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	useOfflineReadOnlyQuery(t, primaryPath, legacyPath)

	output, err := runReadOnlyStatus(t, FormatJson)
	if err != nil {
		t.Fatal(err)
	}
	var response rpc.StatusResponse
	if err = json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatalf("decode status output %q: %v", output, err)
	}
	if response.CurrentConnectionID != "conn-a" || len(response.List) != 1 {
		t.Fatalf("offline response=%+v", &response)
	}
	status := response.List[0]
	if status.ConnectionID != "conn-a" || status.Namespace != "workloads" || status.Kubeconfig != "/tmp/cluster-a-config" {
		t.Fatalf("offline identity=%+v", status)
	}
	if status.Status != "daemon-not-running" || status.Health != string(lifecycle.HealthUnknown) {
		t.Fatalf("offline health=%+v", status)
	}
	if status.LifecyclePhase != string(lifecycle.PhaseActive) {
		t.Fatalf("offline LifecyclePhase=%q, want Active", status.LifecyclePhase)
	}

	listOutput, err := runReadOnlyConnectionList(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOutput, "conn-a") || !strings.Contains(listOutput, "daemon-not-running") {
		t.Fatalf("offline connection list=%q", listOutput)
	}

	after, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, legacyBytes) {
		t.Fatal("read-only queries changed legacy bytes")
	}
	for _, path := range []string{primaryPath, legacyPath + ".v1.backup"} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read-only queries created %s", path)
		}
	}
}

func TestOfflineStatusReadsV2WithoutWrites(t *testing.T) {
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "resources.yaml")
	legacyPath := filepath.Join(dir, "db")
	store, err := lifecyclestore.Open(primaryPath)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		ConnectionID: "conn-v2", WorkloadNamespace: "v2-workloads", OriginKubeconfigPath: "/tmp/v2-config",
	})
	if err != nil {
		t.Fatal(err)
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-v2"}
	if err = store.Update(func(state *lifecycle.State) error {
		state.CurrentConnectionID = key.ID
		state.Resources[key] = &lifecycle.ResourceRecord{
			Key: key, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseDeleting,
			Health: lifecycle.HealthUnhealthy, LastError: "stored error",
			DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(primaryPath)
	if err != nil {
		t.Fatal(err)
	}
	useOfflineReadOnlyQuery(t, primaryPath, legacyPath)

	output, err := runReadOnlyStatus(t, FormatJson)
	if err != nil {
		t.Fatal(err)
	}
	var response rpc.StatusResponse
	if err = json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.List) != 1 {
		t.Fatalf("v2 status response=%+v", &response)
	}
	status := response.List[0]
	if status.ConnectionID != "conn-v2" || status.Status != "daemon-not-running" || status.Health != string(lifecycle.HealthUnknown) ||
		status.LifecyclePhase != string(lifecycle.PhaseDeleting) || status.LastError != "stored error" || status.ResourceRefs["ID"] != "conn-v2" {
		t.Fatalf("v2 offline status=%+v", status)
	}
	after, err := os.ReadFile(primaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatal("read-only v2 query changed Store bytes")
	}
	if _, err = os.Stat(legacyPath + ".v1.backup"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only v2 query created a legacy backup")
	}
}

func TestOfflineReadOnlyCommandsMissingStoreSucceed(t *testing.T) {
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "resources.yaml")
	legacyPath := filepath.Join(dir, "db")
	useOfflineReadOnlyQuery(t, primaryPath, legacyPath)

	output, err := runReadOnlyStatus(t, FormatJson)
	if err != nil {
		t.Fatal(err)
	}
	if output != "" {
		t.Fatalf("missing-store status output=%q, want empty", output)
	}
	listOutput, err := runReadOnlyConnectionList(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOutput, "CONNECTION ID") {
		t.Fatalf("missing-store list output=%q", listOutput)
	}
	for _, path := range []string{primaryPath, legacyPath, legacyPath + ".v1.backup"} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing-store query created %s", path)
		}
	}
}

type readOnlyRPCClient struct {
	rpc.DaemonClient
	statusResponse *rpc.StatusResponse
	listResponse   *rpc.ConnectionListResponse
	statusErr      error
	listErr        error
	statusCalls    int
	listCalls      int
}

func (c *readOnlyRPCClient) Status(context.Context, *rpc.StatusRequest, ...grpc.CallOption) (*rpc.StatusResponse, error) {
	c.statusCalls++
	return c.statusResponse, c.statusErr
}

func (c *readOnlyRPCClient) ConnectionList(context.Context, *rpc.ConnectionListRequest, ...grpc.CallOption) (*rpc.ConnectionListResponse, error) {
	c.listCalls++
	return c.listResponse, c.listErr
}

func TestReadOnlyCommandsPreferRunningDaemon(t *testing.T) {
	status := &rpc.Status{
		ConnectionID: "conn-live", Namespace: "workloads", Status: "connected",
		LifecyclePhase: string(lifecycle.PhaseActive), Health: string(lifecycle.HealthHealthy),
		LastError: "previous error", ResourceRefs: map[string]string{"DataPlaneRef": "conn-live"},
	}
	client := &readOnlyRPCClient{
		statusResponse: &rpc.StatusResponse{CurrentConnectionID: "conn-live", List: []*rpc.Status{status}},
		listResponse:   &rpc.ConnectionListResponse{CurrentConnectionID: "conn-live", List: []*rpc.Status{status}},
	}
	oldClient, oldSnapshot := readOnlyDaemonClient, readOnlySnapshot
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) { return client, nil }
	readOnlySnapshot = func() (lifecycle.State, error) {
		t.Fatal("online query read an offline snapshot")
		return lifecycle.State{}, nil
	}
	t.Cleanup(func() {
		readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
	})

	output, err := runReadOnlyStatus(t, FormatJson)
	if err != nil {
		t.Fatal(err)
	}
	var response rpc.StatusResponse
	if err = json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatal(err)
	}
	got := response.List[0]
	if got.Status != "connected" || got.Health != string(lifecycle.HealthHealthy) || got.LastError != "previous error" || got.ResourceRefs["DataPlaneRef"] != "conn-live" {
		t.Fatalf("online additive status=%+v", got)
	}
	listOutput, err := runReadOnlyConnectionList(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOutput, "connected") || strings.Contains(listOutput, "daemon-not-running") {
		t.Fatalf("online connection list=%q", listOutput)
	}
	if client.statusCalls != 1 || client.listCalls != 1 {
		t.Fatalf("RPC calls status=%d list=%d, want one each", client.statusCalls, client.listCalls)
	}
}

func TestReadOnlyCommandsClassifyAcquisitionErrors(t *testing.T) {
	commands := []struct {
		name string
		run  func(*testing.T) (string, error)
	}{
		{name: "status", run: func(t *testing.T) (string, error) { return runReadOnlyStatus(t, FormatJson) }},
		{name: "connection-list", run: runReadOnlyConnectionList},
	}
	acquisitionErrors := []struct {
		name    string
		err     error
		offline bool
	}{
		{name: "daemon-not-running", err: config.ErrDaemonNotRunning, offline: true},
		{name: "unavailable", err: status.Error(codes.Unavailable, "daemon socket unavailable"), offline: true},
		{name: "version-mismatch", err: config.ErrDaemonVersionMismatch},
		{name: "upgrade-internal", err: status.Error(codes.Internal, "upgrade probe failed")},
		{name: "unexpected-health-error", err: errors.New("health probe failed")},
	}
	for _, command := range commands {
		for _, acquisition := range acquisitionErrors {
			t.Run(command.name+"/"+acquisition.name, func(t *testing.T) {
				oldClient, oldSnapshot := readOnlyDaemonClient, readOnlySnapshot
				snapshotCalls := 0
				readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) { return nil, acquisition.err }
				readOnlySnapshot = func() (lifecycle.State, error) {
					snapshotCalls++
					return lifecycle.NewState(), nil
				}
				t.Cleanup(func() {
					readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
				})

				_, err := command.run(t)
				if acquisition.offline {
					if err != nil {
						t.Fatalf("unavailable acquisition returned error: %v", err)
					}
					if snapshotCalls != 1 {
						t.Fatalf("offline snapshot calls=%d, want 1", snapshotCalls)
					}
					return
				}
				if !errors.Is(err, acquisition.err) {
					t.Fatalf("acquisition error=%v, want %v", err, acquisition.err)
				}
				if snapshotCalls != 0 {
					t.Fatalf("unexpected acquisition error read offline Store %d times", snapshotCalls)
				}
			})
		}
	}
}

func TestReadOnlyCommandsPropagateRPCError(t *testing.T) {
	rpcErr := status.Error(codes.Unavailable, "status RPC failed after acquisition")
	client := &readOnlyRPCClient{statusErr: rpcErr, listErr: rpcErr}
	oldClient, oldSnapshot := readOnlyDaemonClient, readOnlySnapshot
	snapshotCalls := 0
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) { return client, nil }
	readOnlySnapshot = func() (lifecycle.State, error) {
		snapshotCalls++
		return lifecycle.NewState(), nil
	}
	t.Cleanup(func() {
		readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
	})

	if _, err := runReadOnlyStatus(t, FormatJson); !errors.Is(err, rpcErr) {
		t.Fatalf("Status RPC error=%v, want %v", err, rpcErr)
	}
	if _, err := runReadOnlyConnectionList(t); !errors.Is(err, rpcErr) {
		t.Fatalf("ConnectionList RPC error=%v, want %v", err, rpcErr)
	}
	if snapshotCalls != 0 {
		t.Fatalf("post-acquisition RPC errors read offline Store %d times", snapshotCalls)
	}
}
