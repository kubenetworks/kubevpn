//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

type readOnlyUpgradeServer struct {
	rpc.UnimplementedDaemonServer
	home string
}

func (s readOnlyUpgradeServer) Upgrade(context.Context, *rpc.UpgradeRequest) (*rpc.UpgradeResponse, error) {
	return &rpc.UpgradeResponse{NeedUpgrade: true}, nil
}

func (s readOnlyUpgradeServer) Quit(stream rpc.Daemon_QuitServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	for _, name := range []string{"quit-called", "cleanup-called"} {
		if err := os.WriteFile(filepath.Join(s.home, name), []byte("unexpected"), 0600); err != nil {
			return err
		}
	}
	if err := os.WriteFile(config.GetLifecycleStorePath(), []byte("mutated by quit"), 0600); err != nil {
		return err
	}
	return stream.Send(&rpc.QuitResponse{})
}

func runReadOnlyUpgradeHelper() error {
	listener, err := net.Listen("unix", config.GetSockPath(false))
	if err != nil {
		return err
	}
	defer listener.Close()
	grpcServer := grpc.NewServer()
	defer grpcServer.Stop()
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)
	rpc.RegisterDaemonServer(grpcServer, readOnlyUpgradeServer{home: os.Getenv("HOME")})
	go func() { _ = grpcServer.Serve(listener) }()

	storeBefore := []byte("original lifecycle store")
	if err = os.WriteFile(config.GetLifecycleStorePath(), storeBefore, 0600); err != nil {
		return err
	}
	client, err := GetReadOnlyClient(false)
	if client != nil {
		return errors.New("read-only acquisition returned a client for an incompatible daemon")
	}
	if !errors.Is(err, config.ErrDaemonVersionMismatch) {
		return fmt.Errorf("read-only acquisition error=%v, want ErrDaemonVersionMismatch", err)
	}
	for _, name := range []string{"quit-called", "cleanup-called", "started", "exited"} {
		if _, statErr := os.Stat(filepath.Join(os.Getenv("HOME"), name)); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("read-only acquisition caused side effect %s", name)
		}
	}
	storeAfter, err := os.ReadFile(config.GetLifecycleStorePath())
	if err != nil {
		return err
	}
	if !bytes.Equal(storeAfter, storeBefore) {
		return fmt.Errorf("read-only acquisition changed Store bytes: before=%q after=%q", storeBefore, storeAfter)
	}
	return nil
}

func TestReadOnlyClientNeedUpgradeDoesNotQuitOrMutateStore(t *testing.T) {
	home := newDaemonTestHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = daemonHelperEnv(home, "read-only-upgrade")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read-only upgrade helper failed: %v\n%s", err, output)
	}
}
