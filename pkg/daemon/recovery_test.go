//go:build !windows

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func newRecoveryTestServer(t *testing.T, restore func()) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "kv-recovery-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "recovery.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	healthServer := health.NewServer()
	grpcServer := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})
	startRecoveryHealth(healthServer, restore)
	return sockPath
}

func TestRecoveryHealthWaitsForRestore(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	sockPath := newRecoveryTestServer(t, func() {
		close(started)
		<-release
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waitForRecovery(ctx, sockPath) }()
	<-started
	select {
	case err := <-done:
		t.Fatalf("recovery wait returned before replay completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("recovery wait failed: %v", err)
	}
}

func TestRecoveryHealthImmediateCompletion(t *testing.T) {
	sockPath := newRecoveryTestServer(t, func() {})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("empty recovery did not complete: %v", err)
	}
}

func TestRecoveryHealthHonorsContext(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	sockPath := newRecoveryTestServer(t, func() { <-release })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := waitForRecovery(ctx, sockPath)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("recovery wait error=%v, want DeadlineExceeded", err)
	}
}

func TestRecoveryHealthUsesConfiguredTimeoutWithoutCallerDeadline(t *testing.T) {
	oldTimeout, oldInterval := recoveryWaitTimeout, recoveryPollInterval
	recoveryWaitTimeout = 80 * time.Millisecond
	recoveryPollInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		recoveryWaitTimeout, recoveryPollInterval = oldTimeout, oldInterval
	})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	sockPath := newRecoveryTestServer(t, func() { <-release })
	started := time.Now()
	err := waitForRecovery(context.Background(), sockPath)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("recovery wait error=%v, want helper DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed < 60*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("helper-owned timeout elapsed=%s, want approximately 80ms", elapsed)
	}
}
