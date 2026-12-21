//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/action"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/elevate"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

const retainedStoreStatusMode = "retained-store-status"

type retainedStoreStatusResult struct {
	Error                string
	ConnectionID         string
	Namespace            string
	ReplayedConnectionID string
	ReplayedOwnerID      string
}

type retainedStoreReplay struct {
	ConnectionID string
	OwnerID      string
}

func TestIntegration_StatusStartupReplaysRetainedStoreBeforeQuery(t *testing.T) {
	home := newDaemonTestHome(t)
	writeRetainedStatusStore(t, home)
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(home, "stop-user"), nil, 0o600)
		_ = os.WriteFile(filepath.Join(home, "stop-root"), nil, 0o600)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = daemonHelperEnv(home, retainedStoreStatusMode)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("retained-Store status helper failed: %v\n%s", err, output)
	}
	var result retainedStoreStatusResult
	if err = json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode retained-Store status result %q: %v", output, err)
	}
	if result.Error != "" {
		t.Fatalf("retained-Store status failed: %s", result.Error)
	}
	for _, name := range []string{"started-user", "started-root"} {
		if _, err = os.Stat(filepath.Join(home, name)); err != nil {
			t.Fatalf("status startup did not start both daemons: %s: %v", name, err)
		}
	}
	if result.ConnectionID != "conn-retained" || result.Namespace != "work" {
		t.Fatalf("Status returned before persisted replay: %+v", result)
	}
	if result.ReplayedConnectionID != "conn-retained" || result.ReplayedOwnerID != "retained-owner" {
		t.Fatalf("replayed request lost persisted identity: %+v", result)
	}
}

func writeRetainedStatusStore(t *testing.T, home string) {
	t.Helper()
	requestRaw, err := proto.Marshal(&rpc.ConnectRequest{
		ConnectionID: "conn-retained", ManagerNamespace: "manager", Namespace: "work",
		KubeconfigBytes: "fake-control-peer-no-cluster",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: requestRaw, OwnerID: "retained-owner", ConnectionID: "conn-retained",
		ManagerNamespace: "manager", WorkloadNamespace: "work",
	})
	if err != nil {
		t.Fatal(err)
	}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-retained"}
	store, err := lifecyclestore.Open(filepath.Join(home, config.HOME, config.Daemon, "resources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Phase: lifecycle.PhaseCleanupPending, Requires: []lifecycle.ResourceKey{managerKey},
			DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func runRetainedStoreStatusHelper(isSudo bool) error {
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		return serveRetainedStorePeer(isSudo)
	}
	// Exercise the real dual-daemon startup path without privilege elevation. Both
	// launched processes are isolated fake peers owned by this test HOME.
	daemonProcessLauncher = func(exe string, sudo bool) (string, error) {
		output, path, err := openDaemonStartupLog(sudo)
		if err != nil {
			return path, err
		}
		defer output.Close()
		args := []string{"daemon"}
		if sudo {
			args = append(args, "--sudo")
		}
		return path, elevate.RunCmd(exe, args, output)
	}
	home := os.Getenv("HOME")
	defer stopRetainedStorePeers(home)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = StartupDaemon(ctx, exe); err != nil {
		return encodeRetainedStoreStatusResult(retainedStoreStatusResult{Error: err.Error()})
	}
	// Keep replay blocked until the startup phase has returned. A missing recovery
	// wait would query the fake control peer while its Status response is empty.
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(home, "allow-replay"), nil, 0o600)
	}()
	if err = WaitForRecovery(ctx); err != nil {
		return encodeRetainedStoreStatusResult(retainedStoreStatusResult{Error: err.Error()})
	}
	client, err := GetClient(false)
	if err != nil {
		return encodeRetainedStoreStatusResult(retainedStoreStatusResult{Error: err.Error()})
	}
	response, err := client.Status(ctx, &rpc.StatusRequest{})
	if err != nil {
		return encodeRetainedStoreStatusResult(retainedStoreStatusResult{Error: err.Error()})
	}
	result := retainedStoreStatusResult{}
	if len(response.GetList()) != 0 {
		result.ConnectionID = response.GetList()[0].GetConnectionID()
		result.Namespace = response.GetList()[0].GetNamespace()
	}
	replayBytes, readErr := os.ReadFile(filepath.Join(home, "replayed.json"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	if len(replayBytes) != 0 {
		var replay retainedStoreReplay
		if err = json.Unmarshal(replayBytes, &replay); err != nil {
			return err
		}
		result.ReplayedConnectionID = replay.ConnectionID
		result.ReplayedOwnerID = replay.OwnerID
	}
	return encodeRetainedStoreStatusResult(result)
}

func encodeRetainedStoreStatusResult(result retainedStoreStatusResult) error {
	return json.NewEncoder(os.Stdout).Encode(result)
}

func stopRetainedStorePeers(home string) {
	_ = os.WriteFile(filepath.Join(home, "stop-user"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(home, "stop-root"), nil, 0o600)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !pidFileProcessAlive(config.GetPidPath(false)) && !pidFileProcessAlive(config.GetPidPath(true)) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type retainedStorePeer struct {
	rpc.UnimplementedDaemonServer
	isSudo bool
	home   string

	mu       sync.RWMutex
	response *rpc.StatusResponse
}

func (p *retainedStorePeer) Upgrade(context.Context, *rpc.UpgradeRequest) (*rpc.UpgradeResponse, error) {
	return &rpc.UpgradeResponse{}, nil
}

func (p *retainedStorePeer) Identify(context.Context, *rpc.IdentifyRequest) (*rpc.IdentifyResponse, error) {
	return &rpc.IdentifyResponse{ID: fmt.Sprintf("retained-store-peer-%t", p.isSudo)}, nil
}

func (p *retainedStorePeer) Status(context.Context, *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	if p.isSudo {
		return &rpc.StatusResponse{}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.response == nil {
		return &rpc.StatusResponse{}, nil
	}
	return proto.Clone(p.response).(*rpc.StatusResponse), nil
}

func (p *retainedStorePeer) Connect(stream rpc.Daemon_ConnectServer) error {
	request, err := stream.Recv()
	if err != nil {
		return err
	}
	if p.isSudo {
		return stream.Send(&rpc.ConnectResponse{ConnectionID: request.GetConnectionID()})
	}
	if err = waitForRetainedStoreReplayGate(stream.Context(), filepath.Join(p.home, "allow-replay")); err != nil {
		return err
	}
	replayBytes, err := json.Marshal(retainedStoreReplay{ConnectionID: request.GetConnectionID(), OwnerID: request.GetOwnerID()})
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(p.home, "replayed.json"), replayBytes, 0o600); err != nil {
		return err
	}
	p.mu.Lock()
	p.response = &rpc.StatusResponse{List: []*rpc.Status{{
		ConnectionID: request.GetConnectionID(), Namespace: request.GetNamespace(), Status: action.StatusOk,
		LifecyclePhase: string(lifecycle.PhaseCleanupPending), Health: string(lifecycle.HealthUnknown),
	}}}
	p.mu.Unlock()
	return stream.Send(&rpc.ConnectResponse{ConnectionID: request.GetConnectionID()})
}

func waitForRetainedStoreReplayGate(ctx context.Context, path string) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func serveRetainedStorePeer(isSudo bool) error {
	home := os.Getenv("HOME")
	role := "user"
	if isSudo {
		role = "root"
	}
	listener, err := net.Listen("unix", config.GetSockPath(isSudo))
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(config.GetSockPath(isSudo), config.FileModeSocket); err != nil {
		return err
	}
	if err = writePIDToFile(isSudo); err != nil {
		return err
	}
	peer := &retainedStorePeer{isSudo: isSudo, home: home}
	server := grpc.NewServer()
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(server, healthServer)
	if !isSudo {
		logFile := &lumberjack.Logger{Filename: filepath.Join(home, "retained-store-recovery.log")}
		defer logFile.Close()
		recoveryServer := &action.Server{GetClient: GetClient, LogFile: logFile}
		startRecoveryHealth(healthServer, func() { recoveryServer.RestoreAndReconcile(context.Background()) })
	}
	rpc.RegisterDaemonServer(server, peer)
	go func() { _ = server.Serve(listener) }()
	if err = os.WriteFile(filepath.Join(home, "started-"+role), nil, 0o600); err != nil {
		return err
	}
	for {
		if _, err = os.Stat(filepath.Join(home, "stop-"+role)); err == nil {
			server.Stop()
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}
