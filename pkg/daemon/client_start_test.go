//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

const startupTestEnv = "KUBEVPN_DAEMON_START_TEST"

type startupResult struct {
	Error    string
	Deadline bool
	Canceled bool
}

func TestMain(m *testing.M) {
	if os.Getenv(startupTestEnv) != "" {
		if err := runStartupHelper(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The child serves real gRPC without SvrOption.Start's networking, persistence,
// watchdog and global logger side effects.
type startupServer struct {
	rpc.UnimplementedDaemonServer
}

func (startupServer) Upgrade(context.Context, *rpc.UpgradeRequest) (*rpc.UpgradeResponse, error) {
	return &rpc.UpgradeResponse{}, nil
}

func holdUnresponsiveSocket(isSudo bool) (net.Listener, error) {
	listener, err := net.Listen("unix", config.GetSockPath(isSudo))
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			defer conn.Close()
		}
	}()
	return listener, nil
}

func waitForStartupFile(path string) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runStopHelper(mode string, isSudo bool) error {
	opt := &SvrOption{IsSudo: isSudo, ID: os.Getenv("KUBEVPN_DAEMON_INSTANCE_ID")}
	serveDone := make(chan error, 1)
	go func() {
		err := opt.Start(context.Background())
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveDone <- err
	}()
	home := os.Getenv("HOME")
	cancelCalls := 0
	switch mode {
	case "stop-quit":
		if err := waitForStartupFile(filepath.Join(home, "arm")); err != nil {
			return err
		}
		var previous func()
		previous = opt.svr.SetCancel(func() {
			if err := os.WriteFile(filepath.Join(home, "cancel-started"), nil, 0o600); err != nil {
				panic(err)
			}
			if err := waitForStartupFile(filepath.Join(home, "release")); err != nil {
				panic(err)
			}
			previous()
		})
		go func() {
			<-opt.ctx.Done()
			if err := os.WriteFile(filepath.Join(home, "stop-context-canceled"), nil, 0o600); err != nil {
				panic(err)
			}
		}()
		if err := os.WriteFile(filepath.Join(home, "armed"), nil, 0o600); err != nil {
			return err
		}
	case "cancel-panic-stop":
		if err := waitForStartupFile(filepath.Join(home, "arm")); err != nil {
			return err
		}
		var previous func()
		previous = opt.svr.SetCancel(func() {
			cancelCalls++
			previous()
			panic("cancel exploded")
		})
	}
	if err := waitForStartupFile(filepath.Join(home, "stop")); err != nil {
		return err
	}

	if mode == "repeat-stop" {
		dbPath := config.GetDBPath()
		if err := os.WriteFile(dbPath, []byte("first stop must clean"), 0o600); err != nil {
			return err
		}
	}
	if mode == "stop-quit" {
		if err := os.WriteFile(filepath.Join(home, "stop-started"), nil, 0o600); err != nil {
			return err
		}
	}
	opt.Stop()
	if mode == "stop-quit" {
		if err := os.WriteFile(filepath.Join(home, "stop-returned"), nil, 0o600); err != nil {
			return err
		}
	}
	if mode == "repeat-stop" {
		dbPath := config.GetDBPath()
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("first Stop did not clean persisted state: %w", err)
		}
		if err := os.WriteFile(dbPath, []byte("second stop must not clean again"), 0o600); err != nil {
			return err
		}
		opt.Stop()
		if _, err := os.Stat(dbPath); err != nil {
			return fmt.Errorf("repeated Stop repeated resource cleanup: %w", err)
		}
	}
	if mode == "cancel-panic-stop" {
		if err := opt.svr.Quit(nil); err == nil {
			return errors.New("Quit after Stop forgot the Cancel panic")
		}
		if cancelCalls != 1 {
			return fmt.Errorf("panicking Cancel ran %d times, want exactly one", cancelCalls)
		}
	}
	select {
	case err := <-serveDone:
		// Mirror CmdDaemon's deferred Stop after Start/Serve returns. It must be
		// a no-op, including for the recreated DB in repeat-stop mode.
		opt.Stop()
		return err
	case <-time.After(3 * time.Second):
		return errors.New("daemon Start did not return after Stop")
	}
}

func runStartupHelper() error {
	time.AfterFunc(45*time.Second, func() { os.Exit(2) })
	isSudo := os.Getenv("KUBEVPN_DAEMON_START_SUDO") == "1"
	mode := os.Getenv(startupTestEnv)
	if mode == retainedStoreStatusMode {
		if len(os.Args) > 2 && os.Args[2] == "--sudo" {
			isSudo = true
		}
		return runRetainedStoreStatusHelper(isSudo)
	}
	if mode == "read-only-upgrade" {
		return runReadOnlyUpgradeHelper()
	}
	if mode == "instance" {
		opt := &SvrOption{IsSudo: isSudo, ID: os.Getenv("KUBEVPN_DAEMON_INSTANCE_ID")}
		err := opt.Start(context.Background())
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
	if mode == "stop" || mode == "repeat-stop" || mode == "stop-quit" || mode == "cancel-panic-stop" {
		return runStopHelper(mode, isSudo)
	}
	if mode == "reject-timeout" || mode == "live-probe-error" {
		listener, err := holdUnresponsiveSocket(isSudo)
		if err != nil {
			return err
		}
		defer listener.Close()
		if err = writePIDToFile(isSudo); err != nil {
			return err
		}
		config.DaemonProbeTimeout = 100 * time.Millisecond
		if mode == "reject-timeout" {
			if err = rejectActiveDaemonSocket(context.Background(), isSudo); err == nil {
				return fmt.Errorf("timeout incorrectly authorized stale socket removal")
			}
			_, err = os.Stat(config.GetSockPath(isSudo))
			return err
		}
		before, err := os.ReadFile(config.GetPidPath(isSudo))
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err = runDaemon(ctx, exe, isSudo); err == nil {
			return fmt.Errorf("live probe failure unexpectedly launched a replacement")
		}
		after, readErr := os.ReadFile(config.GetPidPath(isSudo))
		if readErr != nil || !bytes.Equal(before, after) {
			return fmt.Errorf("live daemon PID changed: before=%q after=%q err=%v", before, after, readErr)
		}
		if _, statErr := os.Stat(filepath.Join(os.Getenv("HOME"), "started")); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("replacement process was launched: %v", statErr)
		}
		return nil
	}
	if mode == "startup-lock-timeout" {
		lock, err := acquireDaemonStartupLock(context.Background(), isSudo)
		if err != nil {
			return err
		}
		defer lock.Close()
		config.DaemonStartupLockTimeout = 100 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		err = runDaemon(ctx, exe, isSudo)
		if !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("startup lock wait did not time out: %v", err)
		}
		return nil
	}
	if mode == "startup-unavailable" {
		sockPath := config.GetSockPath(isSudo)
		listener, err := net.Listen("unix", sockPath)
		if err != nil {
			return err
		}
		listener.(*net.UnixListener).SetUnlinkOnClose(false)
		if err = listener.Close(); err != nil {
			return err
		}
		if err = writePIDToFile(isSudo); err != nil {
			return err
		}
		before, err := os.ReadFile(config.GetPidPath(isSudo))
		if err != nil {
			return err
		}
		recovered := make(chan error, 1)
		go func() {
			time.Sleep(150 * time.Millisecond)
			if err := os.Remove(sockPath); err != nil {
				recovered <- err
				return
			}
			lis, err := net.Listen("unix", sockPath)
			if err != nil {
				recovered <- err
				return
			}
			s := grpc.NewServer()
			hs := health.NewServer()
			hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
			grpc_health_v1.RegisterHealthServer(s, hs)
			rpc.RegisterDaemonServer(s, startupServer{})
			go func() { _ = s.Serve(lis) }()
			recovered <- nil
		}()
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runErr := runDaemon(ctx, exe, isSudo)
		if recoveryErr := <-recovered; recoveryErr != nil {
			return recoveryErr
		}
		after, readErr := os.ReadFile(config.GetPidPath(isSudo))
		if readErr != nil || !bytes.Equal(before, after) {
			return fmt.Errorf("live daemon PID changed: before=%q after=%q err=%v", before, after, readErr)
		}
		if _, statErr := os.Stat(filepath.Join(os.Getenv("HOME"), "started")); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("replacement process was launched: %v", statErr)
		}
		result := startupResult{}
		if runErr != nil {
			result.Error = runErr.Error()
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if mode == "upgrade-exit-window" && len(os.Args) <= 1 {
		listener, err := holdUnresponsiveSocket(isSudo)
		if err != nil {
			return err
		}
		defer listener.Close()
		if err = writePIDToFile(isSudo); err != nil {
			return err
		}
		config.DaemonProbeTimeout = 50 * time.Millisecond
		go func() {
			// Simulate the old daemon finishing its exit after the second probe
			// has already observed an unavailable socket.
			time.Sleep(150 * time.Millisecond)
			_ = listener.Close()
			_ = os.Remove(config.GetPidPath(isSudo))
		}()
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = runDaemonWithProbe(ctx, exe, isSudo, config.ErrDaemonVersionMismatch)
		result := startupResult{}
		if err != nil {
			result.Error = err.Error()
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if mode == "unresponsive" {
		lis, err := holdUnresponsiveSocket(isSudo)
		if err != nil {
			return err
		}
		defer lis.Close()
		config.DaemonProbeTimeout = 100 * time.Millisecond
		_, err = GetClient(isSudo)
		result := startupResult{Deadline: errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded}
		if err != nil {
			result.Error = err.Error()
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		home := os.Getenv("HOME")
		started, err := os.OpenFile(filepath.Join(home, "started"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(started, "%d\n", os.Getpid())
		if closeErr := started.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		defer func() { _ = os.WriteFile(filepath.Join(home, "exited"), nil, 0600) }()
		fmt.Fprintln(os.Stdout, "daemon startup stdout")
		fmt.Fprintln(os.Stderr, "daemon startup stderr")
		if mode == "crash" {
			return fmt.Errorf("fatal synthetic daemon startup")
		}
		if mode == "no-pid" || mode == "cancel" {
			for {
				if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "stop")); err == nil {
					return nil
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if mode == "pid-error" {
			// Replace the parent directory after runDaemon has removed the stale PID.
			dir := filepath.Dir(config.GetPidPath(isSudo))
			if err := os.Rename(dir, dir+".saved"); err != nil {
				return err
			}
			return os.WriteFile(dir, []byte("not a directory"), 0600)
		}
		lis, err := net.Listen("unix", config.GetSockPath(isSudo))
		if err != nil {
			return err
		}
		defer lis.Close()
		s := grpc.NewServer()
		defer s.Stop()
		hs := health.NewServer()
		hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
		grpc_health_v1.RegisterHealthServer(s, hs)
		rpc.RegisterDaemonServer(s, startupServer{})
		go func() { _ = s.Serve(lis) }()
		if err := writePIDToFile(isSudo); err != nil {
			return err
		}
		for {
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "stop")); err == nil {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if mode == "missing" {
		exe = filepath.Join(os.Getenv("HOME"), "missing-binary")
	}
	logPath := strings.TrimSuffix(config.GetDaemonLogPath(isSudo), ".log") + ".startup.log"
	if mode == "symlink" {
		target := filepath.Join(os.Getenv("HOME"), "untouched")
		if err := os.WriteFile(target, []byte("do not change"), 0400); err != nil {
			return err
		}
		if err := os.Symlink(target, logPath); err != nil {
			return err
		}
	}
	if mode == "readonly" {
		if err := os.WriteFile(logPath, []byte("old startup"), 0400); err != nil {
			return err
		}
	}
	if mode == "log-error" {
		if err := os.Mkdir(logPath, 0700); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	if mode == "success" || mode == "symlink" || mode == "readonly" {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if mode == "cancel" {
		go func() {
			// Cancel once the child has written stderr into the startup log.
			for ctx.Err() == nil {
				data, _ := os.ReadFile(logPath)
				if strings.Contains(string(data), "daemon startup stderr") {
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	err = runDaemon(ctx, exe, isSudo)
	result := startupResult{Deadline: errors.Is(err, context.DeadlineExceeded), Canceled: errors.Is(err, context.Canceled)}
	if err != nil {
		result.Error = err.Error()
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func TestDaemonStartupLifecycle(t *testing.T) {
	for _, mode := range []string{"success", "symlink", "readonly", "missing", "crash", "no-pid", "cancel", "pid-error", "log-error"} {
		t.Run(mode, func(t *testing.T) { testDaemonStartup(t, mode, false) })
	}
	if os.Getuid() == 0 {
		t.Run("already-root", func(t *testing.T) { testDaemonStartup(t, "success", true) })
	}
}

func testDaemonStartup(t *testing.T, mode string, isSudo bool) {
	t.Helper()
	home, err := os.MkdirTemp("", "kv-start-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	// Stop only the synthetic child owned by this test, after all assertions.
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(home, "stop"), nil, 0600)
		if _, err := os.Stat(filepath.Join(home, "started")); os.IsNotExist(err) {
			return
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(home, "exited")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("synthetic daemon did not acknowledge shutdown")
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), startupTestEnv+"="+mode, "HOME="+home, "KUBECONFIG="+filepath.Join(home, "no-kubeconfig"), "ALL_PROXY=", "all_proxy=")
	role := "user"
	if isSudo {
		role = "root"
		cmd.Env = append(cmd.Env, "KUBEVPN_DAEMON_START_SUDO=1")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("foreground failed: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("foreground did not exit")
	}
	if err := reader.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("output did not reach EOF while daemon lives: %v", err)
	}
	var result startupResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("foreground output contaminated: %q, %v", data, err)
	}
	logPath := filepath.Join(home, ".kubevpn", "log", role+"_daemon.startup.log")
	if mode == "success" || mode == "symlink" || mode == "readonly" {
		if result.Error != "" {
			t.Fatalf("startup failed: %s", result.Error)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, err := grpc.NewClient("unix:"+filepath.Join(home, ".kubevpn", "daemon", role+"_daemon.sock"), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		response, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
		if err != nil || response.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
			t.Fatalf("daemon not serving after EOF: %v, %v", response, err)
		}
	} else {
		if result.Error == "" || !strings.Contains(result.Error, logPath) {
			t.Fatalf("startup error lacks diagnostic path: %+v", result)
		}
		if (mode == "crash" || mode == "no-pid") && !result.Deadline {
			t.Fatalf("deadline cause lost: %+v", result)
		}
		if mode == "cancel" && !result.Canceled {
			t.Fatalf("cancellation cause lost: %+v", result)
		}
	}
	if mode == "log-error" {
		entries, err := os.ReadDir(filepath.Dir(logPath))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != role+"_daemon.startup.log" {
			t.Fatalf("log setup leaked temporary files: %v", entries)
		}
		return
	}
	info, err := os.Lstat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("startup log is not a private regular file: %v", info.Mode())
	}
	data, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "missing" && (!strings.Contains(string(data), "daemon startup stdout") || !strings.Contains(string(data), "daemon startup stderr")) {
		t.Fatalf("missing startup output: %q", data)
	}
	if mode == "crash" && !strings.Contains(string(data), "fatal synthetic daemon startup") {
		t.Fatalf("lost fatal diagnostic: %q", data)
	}
	if mode == "symlink" {
		data, err = os.ReadFile(filepath.Join(home, "untouched"))
		if err != nil || string(data) != "do not change" {
			t.Fatalf("symlink target changed: %q, %v", data, err)
		}
	}
}
