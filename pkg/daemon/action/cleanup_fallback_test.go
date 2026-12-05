package action

import (
	"context"
	"errors"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestQuitStoreFailureWithSyncStateFailsClosed(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-store-failure")
	storeErr := errors.New("store unavailable")
	env.svr.resourceStore = nil
	env.svr.resources = nil
	env.svr.openResourceStore = func() (lifecycle.Store, error) { return nil, storeErr }

	err := env.svr.Quit(&fakeQuitServer{ctx: context.Background()})
	assertGraphFallbackPreserved(t, env, "conn-store-failure", err, storeErr)
}

func TestQuitMissingConnectionRecordWithSyncStateFailsClosed(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-missing-record")
	if err := env.store.Update(func(state *lifecycle.State) error {
		for key := range state.Resources {
			if key != env.managerKey {
				delete(state.Resources, key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	err := env.svr.Quit(&fakeQuitServer{ctx: context.Background()})
	assertGraphFallbackPreserved(t, env, "conn-missing-record", err, config.ErrCleanupFailed)
}

func assertGraphFallbackPreserved(t *testing.T, env *disconnectGraphEnv, connectionID string, err error, causes ...error) {
	t.Helper()
	if !errors.Is(err, config.ErrCleanupFailed) {
		t.Fatalf("cleanup error=%v, want ErrCleanupFailed", err)
	}
	for _, cause := range causes {
		if !errors.Is(err, cause) {
			t.Fatalf("cleanup error=%v, want cause %v", err, cause)
		}
	}
	if got := env.controlCleanupCalls.Load(); got != 0 {
		t.Fatalf("connection-only cleanup ran %d times with live sync state", got)
	}
	env.AssertNotEvent("leave-sync-route")
	env.AssertNotEvent("delete-sync-clone")
	if !env.ConnectionExists(connectionID) {
		t.Fatal("failed closed cleanup removed the runtime connection")
	}
	if env.control.GetSyncSessions()[env.sessionID] == nil {
		t.Fatal("failed closed cleanup discarded public sync metadata")
	}
	if env.svr.getSyncRuntime(env.sessionID) == nil {
		t.Fatal("failed closed cleanup discarded graph-owned sync runtime")
	}
}
