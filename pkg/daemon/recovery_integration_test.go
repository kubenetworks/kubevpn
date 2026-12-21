//go:build !windows

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func startRecoveryDaemon(t *testing.T, home string, sudo bool) (*exec.Cmd, string) {
	t.Helper()
	id := "recovery-user"
	sockPath := filepath.Join(home, ".kubevpn", "daemon", config.SockPath)
	cmd := exec.Command(os.Args[0])
	cmd.Env = daemonHelperEnv(home, "instance")
	if sudo {
		id = "recovery-root"
		sockPath = filepath.Join(home, ".kubevpn", "daemon", config.SudoSockPath)
		cmd.Env = append(cmd.Env, "KUBEVPN_DAEMON_START_SUDO=1")
	}
	cmd.Env = append(cmd.Env, "KUBEVPN_DAEMON_INSTANCE_ID="+id)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start recovery daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitForDaemonIdentity(t, sockPath, id)
	return cmd, sockPath
}

func stopRecoveryDaemon(cmd *exec.Cmd) {
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}

func TestIntegration_RecoveryHealthAcrossDaemonRestart(t *testing.T) {
	home := newDaemonTestHome(t)
	first, sockPath := startRecoveryDaemon(t, home, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("first daemon recovery did not complete: %v", err)
	}
	stopRecoveryDaemon(first)
	_, sockPath = startRecoveryDaemon(t, home, false)
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("restarted daemon recovery did not complete: %v", err)
	}
}

func TestIntegration_RecoveryHealthIsUserOnly(t *testing.T) {
	home := newDaemonTestHome(t)
	_, sockPath := startRecoveryDaemon(t, home, true)
	conn, err := grpc.NewClient("unix:"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: recoveryServiceName})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("sudo recovery health error=%v, want NotFound", err)
	}
}
