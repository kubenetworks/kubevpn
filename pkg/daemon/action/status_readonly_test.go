package action

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

type statusLifecycleEnv struct {
	Store     *lifecyclestore.FileStore
	Server    *Server
	StorePath string
	Observes  atomic.Int32
}

type statusLifecycleSession struct {
	*handler.ConnectOptions
	statusErr error
}

func (s *statusLifecycleSession) GetClusterName() string { return "cluster-a" }
func (s *statusLifecycleSession) StatusSnapshot(context.Context) (handler.SessionStatus, error) {
	return handler.SessionStatus{}, s.statusErr
}

type statusLifecycleAdapter struct{ observes *atomic.Int32 }

func (a statusLifecycleAdapter) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	panic("status must not ensure resources")
}

func (a statusLifecycleAdapter) Delete(context.Context, *lifecycle.ResourceRecord) error {
	panic("status must not delete resources")
}

func (a statusLifecycleAdapter) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	a.observes.Add(1)
	return lifecycle.Observation{
		ObjectRef: record.ObjectRef, Health: lifecycle.HealthHealthy, Revision: record.Revision,
		Attributes: map[string]string{"DataPlaneRef": record.Key.ID},
	}, nil
}

func newStatusLifecycleEnv(t *testing.T) *statusLifecycleEnv {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "resources.yaml")
	store, err := lifecyclestore.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	if err = store.Update(func(state *lifecycle.State) error {
		state.CurrentConnectionID = connectionKey.ID
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseCleanupPending,
			Health: lifecycle.HealthUnhealthy, LastError: "cleanup failed",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env := &statusLifecycleEnv{Store: store, StorePath: storePath}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindConnection: statusLifecycleAdapter{observes: &env.Observes},
	})
	connection := &statusLifecycleSession{ConnectOptions: &handler.ConnectOptions{
		ConnectionID: connectionKey.ID, WorkloadNamespace: "workloads", OriginKubeconfigPath: "/tmp/config",
	}}
	env.Server = &Server{
		registry:      connectionRegistry{list: []handler.Connection{connection}, currentID: connectionKey.ID},
		resourceStore: store,
		resources:     manager,
		sudoHealth:    map[string]tunIP{connectionKey.ID: {status: StatusOk}},
	}
	return env
}

func TestStatusObserveDoesNotWriteStore(t *testing.T) {
	env := newStatusLifecycleEnv(t)
	before := env.Store.Snapshot()
	beforeBytes, err := os.ReadFile(env.StorePath)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := env.Server.Status(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.List) != 1 {
		t.Fatalf("status count=%d, want 1", len(resp.List))
	}
	if got := resp.List[0].Status; got != "cleanup-pending" {
		t.Fatalf("status=%q, want cleanup-pending", got)
	}
	if got := resp.List[0].LifecyclePhase; got != string(lifecycle.PhaseCleanupPending) {
		t.Fatalf("LifecyclePhase=%q, want %q", got, lifecycle.PhaseCleanupPending)
	}
	if got := resp.List[0].Health; got != string(lifecycle.HealthHealthy) {
		t.Fatalf("Health=%q, want live %q", got, lifecycle.HealthHealthy)
	}
	if got := resp.List[0].LastError; got != "cleanup failed" {
		t.Fatalf("LastError=%q, want cleanup failed", got)
	}
	if got := resp.List[0].ResourceRefs["DataPlaneRef"]; got != "conn-a" {
		t.Fatalf("ResourceRefs=%v, want observed DataPlaneRef", resp.List[0].ResourceRefs)
	}
	if got := env.Observes.Load(); got != 1 {
		t.Fatalf("Observe calls=%d, want 1", got)
	}
	if after := env.Store.Snapshot().StoreRevision; after != before.StoreRevision {
		t.Fatalf("revision %d -> %d", before.StoreRevision, after)
	}
	afterBytes, err := os.ReadFile(env.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterBytes, beforeBytes) {
		t.Fatal("status changed lifecycle store bytes")
	}
}

func TestStatusCleanupPendingSurvivesProxyReadError(t *testing.T) {
	env := newStatusLifecycleEnv(t)
	connection, _ := env.Server.registry.find("conn-a")
	connection.(*statusLifecycleSession).statusErr = errors.New("snapshot read failed")

	resp, err := env.Server.Status(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.List[0].Status; got != "cleanup-pending" {
		t.Fatalf("Status=%q, want cleanup-pending", got)
	}
}

func TestStatusLifecyclePhaseRendering(t *testing.T) {
	for _, test := range []struct {
		phase lifecycle.Phase
		want  string
	}{
		{phase: lifecycle.PhaseActive, want: StatusOk},
		{phase: lifecycle.PhaseCreating, want: "creating"},
		{phase: lifecycle.PhaseDeleting, want: "deleting"},
		{phase: lifecycle.PhaseCleanupPending, want: "cleanup-pending"},
	} {
		t.Run(string(test.phase), func(t *testing.T) {
			connection := &statusLifecycleSession{ConnectOptions: &handler.ConnectOptions{ConnectionID: "conn-a"}}
			record := &lifecycle.ResourceRecord{
				Key: lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}, Phase: test.phase,
			}
			status := buildConnectionStatus(connection, map[string]tunIP{"conn-a": {status: StatusOk}}, record)
			if status.Status != test.want {
				t.Fatalf("Status=%q, want %q", status.Status, test.want)
			}
			if status.LifecyclePhase != string(test.phase) {
				t.Fatalf("LifecyclePhase=%q, want %q", status.LifecyclePhase, test.phase)
			}
		})
	}
}

func TestConnectionListObserveDoesNotWriteStore(t *testing.T) {
	env := newStatusLifecycleEnv(t)
	before := env.Store.Snapshot()
	beforeBytes, err := os.ReadFile(env.StorePath)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := env.Server.ConnectionList(context.Background(), &rpc.ConnectionListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.List) != 1 || resp.List[0].Status != "cleanup-pending" {
		t.Fatalf("connection list=%v, want one cleanup-pending connection", resp.List)
	}
	if got := env.Observes.Load(); got != 1 {
		t.Fatalf("Observe calls=%d, want 1", got)
	}
	if after := env.Store.Snapshot().StoreRevision; after != before.StoreRevision {
		t.Fatalf("revision %d -> %d", before.StoreRevision, after)
	}
	afterBytes, err := os.ReadFile(env.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterBytes, beforeBytes) {
		t.Fatal("connection list changed lifecycle store bytes")
	}
}
