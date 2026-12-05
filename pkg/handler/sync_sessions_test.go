package handler

import (
	"context"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestControlSessionTracksIndependentSyncSessions(t *testing.T) {
	client := fake.NewSimpleClientset(&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: config.ConfigMapPodTrafficManager, Namespace: "manager",
	}})
	c := &ConnectOptions{ManagerNamespace: "manager", SessionBase: SessionBase{K8sClient: K8sClient{clientset: client}}}
	defer c.getConfigMapStore().Stop()
	if err := c.EnsureConfigMapSynced(context.Background()); err != nil {
		t.Fatal(err)
	}

	a := &SyncOptions{
		Workloads:           []string{"deployments/z"},
		Headers:             map[string]string{"user": "alice"},
		TargetWorkloadNames: map[string]string{"deployments/z": "deployments/z-sync-a"},
	}
	b := &SyncOptions{
		Workloads:           []string{"deployments/a"},
		Headers:             map[string]string{"user": "bob"},
		TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync-b"},
	}
	c.SetSyncSession("session-b", b)
	c.SetSyncSession("session-a", a)

	sessions := c.GetSyncSessions()
	if len(sessions) != 2 || sessions["session-a"] != a || sessions["session-b"] != b {
		t.Fatalf("sessions=%v", sessions)
	}
	delete(sessions, "session-a")
	if len(c.GetSyncSessions()) != 2 {
		t.Fatal("returned session map aliases connection state")
	}

	snapshot, err := c.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Syncs) != 2 || snapshot.Syncs[0].Workloads[0] != "deployments/z" || snapshot.Syncs[1].Workloads[0] != "deployments/a" {
		t.Fatalf("syncs are not sorted by session ID: %+v", snapshot.Syncs)
	}
	snapshot.Syncs[0].Workloads[0] = "changed"
	snapshot.Syncs[0].Headers["user"] = "changed"
	snapshot.Syncs[0].TargetWorkloadNames["deployments/z"] = "changed"
	again, err := c.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Syncs[0].Workloads[0] != "deployments/z" || again.Syncs[0].Headers["user"] != "alice" || again.Syncs[0].TargetWorkloadNames["deployments/z"] != "deployments/z-sync-a" {
		t.Fatalf("status snapshot aliases sync state: %+v", again.Syncs[0])
	}

	c.RemoveSyncSession("session-a")
	sessions = c.GetSyncSessions()
	if len(sessions) != 1 || sessions["session-b"] != b {
		t.Fatalf("sessions after removal=%v", sessions)
	}
	snapshot, err = c.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Syncs) != 1 || snapshot.Syncs[0].Workloads[0] != "deployments/a" {
		t.Fatalf("syncs after removal=%+v", snapshot.Syncs)
	}
}

func TestControlSessionStatusPreservesSyncNamespaces(t *testing.T) {
	client := fake.NewSimpleClientset(&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: config.ConfigMapPodTrafficManager, Namespace: "manager",
	}})
	c := &ConnectOptions{ManagerNamespace: "manager", SessionBase: SessionBase{K8sClient: K8sClient{clientset: client}}}
	defer c.getConfigMapStore().Stop()
	if err := c.EnsureConfigMapSynced(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.SetSyncSession("session-a", &SyncOptions{
		WorkloadNamespace: "team-a", Workloads: []string{"deployments/z"},
		TargetWorkloadNames: map[string]string{"deployments/z": "deployments/z-sync-a"},
	})
	c.SetSyncSession("session-b", &SyncOptions{
		WorkloadNamespace: "team-b", Workloads: []string{"deployments/a"},
		TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync-b"},
	})

	snapshot, err := c.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Syncs) != 2 {
		t.Fatalf("sync count = %d, want 2", len(snapshot.Syncs))
	}
	if snapshot.Syncs[0].WorkloadNamespace != "team-a" || snapshot.Syncs[1].WorkloadNamespace != "team-b" {
		t.Fatalf("per-session namespaces = %q, %q", snapshot.Syncs[0].WorkloadNamespace, snapshot.Syncs[1].WorkloadNamespace)
	}
	snapshot.Syncs[0].WorkloadNamespace = "mutated"
	again, err := c.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Syncs[0].WorkloadNamespace != "team-a" {
		t.Fatalf("snapshot aliases session namespace: %q", again.Syncs[0].WorkloadNamespace)
	}
}

func TestDataSessionHasNoSyncSessions(t *testing.T) {
	sessions := (&DataSession{}).GetSyncSessions()
	if sessions == nil || len(sessions) != 0 {
		t.Fatalf("data-plane sessions=%v, want an empty non-nil map", sessions)
	}
}
