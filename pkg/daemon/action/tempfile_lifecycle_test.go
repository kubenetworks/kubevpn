package action

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestStartupSweepsOnlyStaleUnreferencedTempFiles(t *testing.T) {
	saveRestoreDB(t)
	now := time.Now()
	referenced := writeActionTempFile(t, "startup-referenced", now.Add(-48*time.Hour))
	fresh := writeActionTempFile(t, "startup-fresh", now.Add(-time.Hour))
	stale := writeActionTempFile(t, "startup-stale", now.Add(-48*time.Hour))
	payload, err := json.Marshal(struct {
		Path string `json:"Path"`
	}{Path: referenced})
	if err != nil {
		t.Fatal(err)
	}
	state := lifecycle.NewState()
	tempKey := lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: "startup-referenced"}
	state.Resources[tempKey] = &lifecycle.ResourceRecord{Key: tempKey, Phase: lifecycle.PhaseActive, DomainRef: lifecycle.DomainRef{Payload: payload}}
	store := &actionSyncStore{state: state}
	svr := &Server{resourceStore: store}

	svr.RestoreAndReconcile(context.Background())
	assertActionTempFileExists(t, referenced)
	assertActionTempFileExists(t, fresh)
	assertActionTempFileMissing(t, stale)
	if _, err := os.Stat(config.GetDBPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup wrote the legacy database: %v", err)
	}
}

func TestQuitRootPreservesUserTempFilesAndStore(t *testing.T) {
	paths := []string{
		writeActionTempFile(t, "root-referenced", time.Now().Add(-48*time.Hour)),
		writeActionTempFile(t, "root-fresh", time.Now()),
		writeActionTempFile(t, "root-stale", time.Now().Add(-48*time.Hour)),
	}
	store := &actionSyncStore{state: lifecycle.NewState()}
	if err := store.Update(func(*lifecycle.State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	revision := store.Snapshot().StoreRevision
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root-quit.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	storeOpened := false
	svr := &Server{
		IsSudo: true, LogFile: logFile, resourceStore: store,
		openResourceStore: func() (lifecycle.Store, error) {
			storeOpened = true
			return nil, errors.New("root must not open the user store")
		},
	}

	if err := svr.Quit(&fakeQuitServer{ctx: context.Background()}); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		assertActionTempFileExists(t, path)
	}
	if storeOpened {
		t.Fatal("root quit opened the user store")
	}
	if got := store.Snapshot().StoreRevision; got != revision {
		t.Fatalf("root quit changed StoreRevision from %d to %d", revision, got)
	}
}

func TestQuitPreservesConnectionPayloadReferenceOnCleanupFailure(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-referenced")
	cleanupErr := errors.New("retain connection")
	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, cleanupErr)
	referenced := writeActionTempFile(t, "connection-referenced", time.Now())
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{OriginKubeconfigPath: referenced, ConnectionID: "conn-referenced"})
	if err != nil {
		t.Fatal(err)
	}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-referenced"}
	if err = env.store.Update(func(state *lifecycle.State) error {
		state.Resources[connectionKey].DomainRef = lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	err = env.svr.Quit(&fakeQuitServer{ctx: context.Background()})
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("quit error = %v, want cleanup failure", err)
	}
	assertActionTempFileExists(t, referenced)
}

func TestRestoreAndReconcileReplaysStoreWithoutLegacyDB(t *testing.T) {
	saveRestoreDB(t)
	request := &rpc.ConnectRequest{Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: "store-kubeconfig"}
	raw, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{RequestRaw: raw, OwnerID: "store-owner", ConnectionID: "conn-v2"})
	if err != nil {
		t.Fatal(err)
	}
	state := lifecycle.NewState()
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-v2"}
	state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Phase: lifecycle.PhaseActive}
	state.Resources[connectionKey] = &lifecycle.ResourceRecord{
		Key: connectionKey, Phase: lifecycle.PhaseCleanupPending, Requires: []lifecycle.ResourceKey{managerKey},
		DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload},
	}
	peer := &recoveryPeer{state: StatusOk}
	client := recoveryGRPCClient(t, peer)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "store-replay.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{LogFile: logFile, resourceStore: &actionSyncStore{state: state}, GetClient: func(bool) (rpc.DaemonClient, error) { return client, nil }}

	svr.RestoreAndReconcile(context.Background())

	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.requests) != 1 {
		t.Fatalf("Store replay sent %d requests, want one", len(peer.requests))
	}
	if got := peer.requests[0]; got.GetOwnerID() != "store-owner" || got.GetKubeconfigBytes() != "store-kubeconfig" {
		t.Fatalf("Store replay changed request: %v", got)
	}
	if len(peer.restores) != 1 || !peer.restores[0] {
		t.Fatalf("Store replay was not marked as restore: %v", peer.restores)
	}
	if _, err := os.Stat(config.GetDBPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Store replay wrote the legacy database: %v", err)
	}
}

func writeActionTempFile(t *testing.T, name string, modified time.Time) string {
	t.Helper()
	path := filepath.Join(config.GetTempPath(), name+"-"+lifecycle.StableID(t.Name()))
	if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	return path
}

func assertActionTempFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func assertActionTempFileMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed: %v", path, err)
	}
}
