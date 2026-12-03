package action

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestLifecycleRecoveryObserveOnlyFailureDoesNotDeleteClone(t *testing.T) {
	deleteCalls := 0
	env := newProductionRecoveryObserverEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleteCalls++
		}
		http.Error(w, "injected observation failure", http.StatusInternalServerError)
	})

	env.svr.RestoreAndReconcile(context.Background())

	if deleteCalls != 0 {
		t.Fatalf("ObserveOnly failure triggered %d clone deletions", deleteCalls)
	}
	snapshot := env.svr.resources.Snapshot()
	session := snapshot.Resources[env.sessionKey]
	if session == nil || session.Phase != lifecycle.PhaseActive || session.Health != lifecycle.HealthUnhealthy || session.LastError == "" {
		t.Fatalf("observed session=%+v, want Active/Unhealthy with retained error", session)
	}
	clone := snapshot.Resources[env.cloneKey]
	if clone == nil || clone.Phase != lifecycle.PhaseActive || clone.ObjectRef != env.objectRef {
		t.Fatalf("observation failure lost clone deletion ownership: %+v", clone)
	}
}

type invalidGraphRecoveryPeer struct {
	recoveryPeer
}

func (p *invalidGraphRecoveryPeer) Status(context.Context, *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	return &rpc.StatusResponse{List: []*rpc.Status{{ConnectionID: "orphan", Status: StatusUnhealthy}}}, nil
}

func TestLifecycleRecoveryInvalidGraphSkipsRootOrphanDeletion(t *testing.T) {
	saveRestoreDB(t)
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{ConnectionID: "tracked", Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: actionSyncKubeconfig})
	encoded, err := json.Marshal(&Config{SchemaVersion: currentConfigSchemaVersion, SecondaryConnect: []*connectionRecord{{ConnectionID: "tracked", RequestRaw: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	writeDBFile(t, encoded)

	missing := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "missing"}
	connection := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "tracked"}
	invalidStore, err := json.Marshal(map[string]any{
		"SchemaVersion": 2,
		"Resources": []lifecycle.ResourceRecord{
			{Key: connection, Phase: lifecycle.PhaseActive},
			{Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "tracked"}, Owner: &missing, Phase: lifecycle.PhaseActive},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(config.GetLifecycleStorePath(), invalidStore, 0600); err != nil {
		t.Fatal(err)
	}
	peer := &invalidGraphRecoveryPeer{}
	client := recoveryGRPCClient(t, peer)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "invalid-graph.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{LogFile: logFile, GetClient: func(bool) (rpc.DaemonClient, error) { return client, nil }}

	svr.RestoreAndReconcile(context.Background())

	peer.mu.Lock()
	disconnects := peer.disconnectCalls
	peer.mu.Unlock()
	if disconnects != 0 {
		t.Fatalf("invalid graph triggered %d root orphan deletions", disconnects)
	}
	after, err := os.ReadFile(config.GetLifecycleStorePath())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, invalidStore) {
		t.Fatal("invalid lifecycle graph was rewritten during startup")
	}
}

func TestLifecycleRecoveryCompleteStorePreservesConnectedAndTrackedRoots(t *testing.T) {
	saveRestoreDB(t)
	var disconnected []string
	client := &fakeSudoClient{statusResp: &rpc.StatusResponse{List: []*rpc.Status{
		{ConnectionID: "orphan-disconnected", Status: StatusFailed},
		{ConnectionID: "orphan-connected", Status: StatusOk},
		{ConnectionID: "tracked-disconnected", Status: StatusFailed},
	}}, disconnected: &disconnected}
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "complete-store.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile:   logFile,
		GetClient: func(bool) (rpc.DaemonClient, error) { return client, nil },
		registry: connectionRegistry{list: []handler.Connection{
			&handler.ConnectOptions{ConnectionID: "tracked-disconnected"},
		}},
	}

	svr.RestoreAndReconcile(context.Background())

	if !reflect.DeepEqual(disconnected, []string{"orphan-disconnected"}) {
		t.Fatalf("root orphan deletions=%v, want only the disconnected untracked session", disconnected)
	}
}
