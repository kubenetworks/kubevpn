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

// TestCleanupConnection_DoesNotOwnSyncSessions verifies that sync cleanup remains
// exclusively with the lifecycle Manager rather than running as a second side path.
func TestCleanupConnection_DoesNotOwnSyncSessions(t *testing.T) {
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

	if err := cleanupConnection(context.Background(), conn); err != nil {
		t.Fatal(err)
	}

	if syncCleanupRan.Load() {
		t.Fatal("cleanupConnection independently ran SyncOptions.Cleanup")
	}
	if !connCleanupRan.Load() {
		t.Fatal("expected ConnectOptions.Cleanup to run (conn rollback func was not called)")
	}
	if got := conn.GetSyncSessions()["test"]; got != syncOpts {
		t.Fatal("cleanupConnection discarded Manager-owned sync metadata")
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

func TestCleanupConnection_LeavesAllSyncSessionsForManager(t *testing.T) {
	conn := &handler.ConnectOptions{}
	failed := &handler.SyncOptions{Workloads: []string{"deployments/a"}}
	failed.SetRouteController(&failingCleanupRouteController{failSource: "deployments/a"})
	succeeded := &handler.SyncOptions{Workloads: []string{"deployments/b"}}
	succeeded.SetRouteController(&failingCleanupRouteController{})
	conn.SetSyncSession("session-a", failed)
	conn.SetSyncSession("session-b", succeeded)

	if err := cleanupConnection(context.Background(), conn); err != nil {
		t.Fatal(err)
	}

	sessions := conn.GetSyncSessions()
	if len(sessions) != 2 || sessions["session-a"] != failed || sessions["session-b"] != succeeded {
		t.Fatalf("cleanupConnection mutated Manager-owned sessions: %v", sessions)
	}
}

type cleanupErrorRouteController struct{ err error }

func (c *cleanupErrorRouteController) GetOwnerID() string { return "owner" }
func (c *cleanupErrorRouteController) LeaveResource(context.Context, []handler.Resources, string) error {
	return c.err
}

type cleanupErrorProxyController struct {
	*handler.ConnectOptions
	sessions   map[string]*handler.SyncOptions
	controlErr error
}

func newFakeProxyController(syncErr, controlErr error) *cleanupErrorProxyController {
	sync := &handler.SyncOptions{Workloads: []string{"deployments/a"}}
	sync.SetRouteController(&cleanupErrorRouteController{err: syncErr})
	return &cleanupErrorProxyController{
		ConnectOptions: &handler.ConnectOptions{},
		sessions:       map[string]*handler.SyncOptions{"session-a": sync},
		controlErr:     controlErr,
	}
}

func (c *cleanupErrorProxyController) GetSyncSessions() map[string]*handler.SyncOptions {
	return c.sessions
}

func (c *cleanupErrorProxyController) RemoveSyncSession(id string) { delete(c.sessions, id) }
func (c *cleanupErrorProxyController) Cleanup(context.Context) error {
	return c.controlErr
}

func TestCleanupConnectionReturnsOnlyControlError(t *testing.T) {
	syncErr := errors.New("sync cleanup")
	controlErr := errors.New("control cleanup")
	conn := newFakeProxyController(syncErr, controlErr)

	err := cleanupConnection(context.Background(), conn)
	if !errors.Is(err, controlErr) || errors.Is(err, syncErr) {
		t.Fatalf("cleanup error = %v, want only the control error", err)
	}
	if len(conn.sessions) != 1 {
		t.Fatal("Manager-owned sync session must remain available")
	}
}
