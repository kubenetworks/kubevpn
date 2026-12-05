package action

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// fakeQuitServer is a minimal rpc.Daemon_QuitServer that captures the messages
// the Quit handler streams back to the CLI. The embedded grpc.ServerStream
// satisfies the unused interface methods (and stays nil — they are never called).
type fakeQuitServer struct {
	grpc.ServerStream
	ctx  context.Context
	sent []string
}

func (f *fakeQuitServer) Send(r *rpc.QuitResponse) error {
	f.sent = append(f.sent, r.GetMessage())
	return nil
}

func (f *fakeQuitServer) Recv() (*rpc.QuitRequest, error) { return &rpc.QuitRequest{}, nil }

func (f *fakeQuitServer) Context() context.Context { return f.ctx }

// preserveDBFile backs up and restores config.GetDBPath() around a test, since
// Quit's deferred CleanupConfig removes it. Mirrors persistence_test.go.
func preserveDBFile(t *testing.T) {
	t.Helper()
	dbPath := config.GetDBPath()
	origData, origErr := os.ReadFile(dbPath)
	t.Cleanup(func() {
		if origErr == nil {
			_ = os.WriteFile(dbPath, origData, 0644)
		} else {
			_ = os.Remove(dbPath)
		}
	})
}

// TestQuit_StepEmittedOnlyByUserDaemon locks the dual-daemon dedup fix: the user
// daemon (orchestrator) renders the "Cleaned up N connections" step exactly once,
// while the sudo daemon cleans up its data-plane connections silently. Both
// daemons must still actually perform the cleanup.
func TestQuit_StepEmittedOnlyByUserDaemon(t *testing.T) {
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "daemon.log")}
	// lumberjack opens the file lazily on first write and keeps the handle open.
	// Close it before t.TempDir's RemoveAll cleanup runs, otherwise Windows
	// refuses to delete the still-open daemon.log and the test fails in cleanup.
	defer func() { _ = logFile.Close() }()

	run := func(t *testing.T, isSudo bool) (stream string, cleanupRan bool) {
		preserveDBFile(t)
		dbPath := config.GetDBPath()
		const persisted = "persisted-connections"
		if err := os.WriteFile(dbPath, []byte(persisted), 0600); err != nil {
			t.Fatalf("write persisted state: %v", err)
		}
		tempFile, err := os.CreateTemp(config.GetTempPath(), "quit-ownership-*")
		if err != nil {
			t.Fatalf("create temporary kubeconfig: %v", err)
		}
		tempPath := tempFile.Name()
		_ = tempFile.Close()
		t.Cleanup(func() { _ = os.Remove(tempPath) })
		referencedFile, err := os.CreateTemp(config.GetTempPath(), "quit-referenced-kubeconfig-*")
		if err != nil {
			t.Fatalf("create referenced temporary kubeconfig: %v", err)
		}
		referencedPath := referencedFile.Name()
		_ = referencedFile.Close()
		t.Cleanup(func() { _ = os.Remove(referencedPath) })
		state := lifecycle.NewState()
		tempKey := lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: referencedPath}
		state.Resources[tempKey] = &lifecycle.ResourceRecord{
			Key: tempKey, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseActive,
			ObjectRef: lifecycle.ObjectRef{Path: referencedPath},
		}

		var ran atomic.Bool
		conn := &handler.ConnectOptions{}
		conn.AddRollbackFunc(func() error {
			ran.Store(true)
			return nil
		})

		svr := &Server{
			IsSudo:  isSudo,
			LogFile: logFile, registry: connectionRegistry{list: []handler.Connection{conn}},
			resourceStore: &actionSyncStore{state: state},
		}
		if !isSudo {
			svr.GetClient = func(bool) (rpc.DaemonClient, error) { return finalReviewRootClient(t), nil }
		}
		resp := &fakeQuitServer{ctx: context.Background()}

		if err := svr.Quit(resp); err != nil {
			t.Fatalf("Quit returned error: %v", err)
		}
		data, err := os.ReadFile(dbPath)
		if isSudo {
			if err != nil || string(data) != persisted {
				t.Fatalf("root daemon must preserve user persisted state: data=%q, err=%v", data, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("user daemon should remove persisted state, got err=%v", err)
		}
		_, tempErr := os.Stat(tempPath)
		if isSudo && tempErr != nil {
			t.Fatalf("root daemon removed a user-owned temporary file: %v", tempErr)
		}
		if !isSudo && !errors.Is(tempErr, os.ErrNotExist) {
			t.Fatalf("user daemon should clean temporary files, got err=%v", tempErr)
		}
		if _, referencedErr := os.Stat(referencedPath); referencedErr != nil {
			t.Fatalf("referenced temporary kubeconfig must survive quit (isSudo=%t): %v", isSudo, referencedErr)
		}
		return strings.Join(resp.sent, "\n"), ran.Load()
	}

	t.Run("user daemon emits the step", func(t *testing.T) {
		stream, cleanupRan := run(t, false)
		if !strings.Contains(stream, "Cleaned up 1 connections") {
			t.Fatalf("user daemon should emit the count step, got stream: %q", stream)
		}
		if !cleanupRan {
			t.Fatal("user daemon should still run connection cleanup")
		}
	})

	t.Run("sudo daemon stays silent but still cleans up", func(t *testing.T) {
		stream, cleanupRan := run(t, true)
		if strings.Contains(stream, "Cleaned up") || strings.Contains(stream, "Cleaning up connections") {
			t.Fatalf("sudo daemon must not emit the count step, got stream: %q", stream)
		}
		if !cleanupRan {
			t.Fatal("sudo daemon should still run connection cleanup silently")
		}
	})
}
