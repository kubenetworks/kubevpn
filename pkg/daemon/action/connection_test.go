package action

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
)

// TestCleanupConnection_NilConn verifies that calling cleanupConnection
// with a nil *ConnectOptions does not panic.
func TestCleanupConnection_NilConn(t *testing.T) {
	// Should not panic.
	cleanupConnection(context.Background(), nil)
}

// TestCleanupConnection_NoSync verifies that Cleanup is called on
// a ConnectOptions with no sync sessions.
func TestCleanupConnection_NoSync(t *testing.T) {
	var cleanupRan atomic.Bool
	conn := &handler.ConnectOptions{}
	conn.AddRollbackFunc(func() error {
		cleanupRan.Store(true)
		return nil
	})

	cleanupConnection(context.Background(), conn)

	if !cleanupRan.Load() {
		t.Fatal("expected ConnectOptions.Cleanup to run (rollback func was not called)")
	}
}

// TestCleanupConnection_WithSync verifies that both Sync.Cleanup and
// ConnectOptions.Cleanup are called when Sync is non-nil.
func TestCleanupConnection_WithSync(t *testing.T) {
	var connCleanupRan atomic.Bool
	var syncCleanupRan atomic.Bool

	syncOpts := &handler.SyncOptions{}
	syncOpts.AddRollbackFunc(func() error {
		syncCleanupRan.Store(true)
		return nil
	})

	conn := &handler.ConnectOptions{}
	conn.SetSyncSession("test", syncOpts)
	conn.AddRollbackFunc(func() error {
		connCleanupRan.Store(true)
		return nil
	})

	cleanupConnection(context.Background(), conn)

	if !syncCleanupRan.Load() {
		t.Fatal("expected SyncOptions.Cleanup to run (sync rollback func was not called)")
	}
	if !connCleanupRan.Load() {
		t.Fatal("expected ConnectOptions.Cleanup to run (conn rollback func was not called)")
	}
	if got := len(conn.GetSyncSessions()); got != 0 {
		t.Fatalf("successful sync cleanup retained %d sessions", got)
	}
}

type failingCleanupRouteController struct{ failSource string }

func (f *failingCleanupRouteController) GetOwnerID() string { return "owner" }
func (f *failingCleanupRouteController) LeaveResource(_ context.Context, resources []handler.Resources, _ string) error {
	for _, resource := range resources {
		if resource.Workload == f.failSource {
			return errors.New("injected route cleanup failure")
		}
	}
	return nil
}

func TestCleanupConnection_RetainsOnlyFailedSyncSession(t *testing.T) {
	conn := &handler.ConnectOptions{}
	failed := &handler.SyncOptions{Workloads: []string{"deployments/a"}}
	failed.SetRouteController(&failingCleanupRouteController{failSource: "deployments/a"})
	succeeded := &handler.SyncOptions{Workloads: []string{"deployments/b"}}
	succeeded.SetRouteController(&failingCleanupRouteController{})
	conn.SetSyncSession("session-a", failed)
	conn.SetSyncSession("session-b", succeeded)

	cleanupConnection(context.Background(), conn)

	sessions := conn.GetSyncSessions()
	if len(sessions) != 1 || sessions["session-a"] != failed || sessions["session-b"] != nil {
		t.Fatalf("cleanup bridge retained the wrong sessions: %v", sessions)
	}
}
