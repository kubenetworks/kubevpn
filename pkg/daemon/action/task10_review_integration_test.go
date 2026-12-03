package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestUninstallRPCResolvesConnectionIdentityAcrossClusters(t *testing.T) {
	_, managerADeleted := newUninstallIdentityAPI(t, "namespace-aaaaaaaaaaaa")
	clusterB, managerBDeleted := newUninstallIdentityAPI(t, "namespace-bbbbbbbbbbbb")
	var cleanupA, cleanupB atomic.Int32
	controlA := &handler.ConnectOptions{ConnectionID: "aaaaaaaaaaaa", ManagerNamespace: "manager"}
	controlA.AddRollbackFunc(func() error { cleanupA.Add(1); return nil })
	controlB := &handler.ConnectOptions{ConnectionID: "bbbbbbbbbbbb", ManagerNamespace: "manager"}
	controlB.AddRollbackFunc(func() error { cleanupB.Add(1); return nil })
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "uninstall-identity.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile:       logFile,
		resourceStore: &actionSyncStore{state: lifecycle.NewState()},
		// Dependency sorting reverses this to A,B. Namespace-only selection therefore
		// chooses A, while the request to cluster B must select B by namespace UID.
		registry: connectionRegistry{list: []handler.Connection{controlB, controlA}, currentID: controlA.ConnectionID},
	}
	req := &rpc.UninstallRequest{Namespace: "manager", KubeconfigBytes: uninstallIdentityKubeconfig(clusterB.URL)}

	err := svr.Uninstall(&uninstallIdentityStream{ctx: context.Background(), req: req})
	if err != nil {
		t.Fatal(err)
	}
	if cleanupA.Load() != 0 || cleanupB.Load() != 1 {
		t.Fatalf("cleanup calls A=%d B=%d, want only requested B", cleanupA.Load(), cleanupB.Load())
	}
	if managerADeleted.Load() || !managerBDeleted.Load() {
		t.Fatalf("manager deletion A=%t B=%t, want only requested B", managerADeleted.Load(), managerBDeleted.Load())
	}
	if connection, _ := svr.registry.find(controlA.ConnectionID); connection != controlA {
		t.Fatal("unrelated connection A was removed")
	}
	if connection, _ := svr.registry.find(controlB.ConnectionID); connection != nil {
		t.Fatal("requested connection B was not removed")
	}
}

func TestQuitStoreOpenFailureCleansEveryRuntimeConnection(t *testing.T) {
	preserveDBFile(t)
	storeErr := errors.New("store open failed")
	cleanupErr := errors.New("connection cleanup failed")
	var failedCalls, successfulCalls atomic.Int32
	failed := &handler.ConnectOptions{ConnectionID: "conn-failed"}
	failed.AddRollbackFunc(func() error {
		failedCalls.Add(1)
		return cleanupErr
	})
	successful := &handler.ConnectOptions{ConnectionID: "conn-successful"}
	successful.AddRollbackFunc(func() error { successfulCalls.Add(1); return nil })
	var canceled atomic.Bool
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "quit-store-open.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile:           logFile,
		registry:          connectionRegistry{list: []handler.Connection{failed, successful}, currentID: failed.ConnectionID},
		openResourceStore: func() (lifecycle.Store, error) { return nil, storeErr },
		Cancel:            func() { canceled.Store(true) },
	}

	err := svr.Quit(&fakeQuitServer{ctx: context.Background()})
	if !errors.Is(err, storeErr) || !errors.Is(err, cleanupErr) {
		t.Fatalf("Quit error=%v, want Store and cleanup causes", err)
	}
	if failedCalls.Load() != 1 || successfulCalls.Load() != 1 {
		t.Fatalf("cleanup attempts failed=%d successful=%d, want one each", failedCalls.Load(), successfulCalls.Load())
	}
	if connection, _ := svr.registry.find(failed.ConnectionID); connection != failed {
		t.Fatal("failed connection lost its runtime retry handle")
	}
	if connection, _ := svr.registry.find(successful.ConnectionID); connection != nil {
		t.Fatal("successfully cleaned connection remains registered")
	}
	if !canceled.Load() {
		t.Fatal("daemon was not stopped after Store and cleanup failures")
	}
}

func TestConnectionUseSerializesWithGraphRemoval(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	env.AddConnection("conn-b")
	if err := env.UseConnection("conn-a"); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	store := &selectionBlockingStore{Store: env.store, target: "conn-b", started: started, release: release}
	env.svr.resourceStore = store
	env.svr.resources = lifecycle.NewManager(store, nil)
	useDone := make(chan error, 1)
	go func() { useDone <- env.UseConnection("conn-b") }()
	<-started

	removeDone := make(chan struct{})
	go func() {
		env.svr.finishConnectionGraphRemoval("conn-b")
		close(removeDone)
	}()
	removedEarly := false
	select {
	case <-removeDone:
		removedEarly = true
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-useDone; err != nil {
		t.Fatalf("ConnectionUse raced with removal: %v", err)
	}
	if !removedEarly {
		<-removeDone
	}
	if got := env.CurrentConnection(); got != "conn-a" {
		t.Fatalf("runtime current=%q after use/remove race, want conn-a", got)
	}
	if got := env.store.Snapshot().CurrentConnectionID; got != "conn-a" {
		t.Fatalf("stored current=%q after use/remove race, want conn-a", got)
	}
}

type selectionBlockingStore struct {
	lifecycle.Store
	target  string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *selectionBlockingStore) Update(fn func(*lifecycle.State) error) error {
	next := s.Store.Snapshot()
	if err := fn(&next); err != nil {
		return err
	}
	if next.CurrentConnectionID == s.target {
		s.once.Do(func() { close(s.started) })
		<-s.release
	}
	return s.Store.Update(fn)
}

type uninstallIdentityStream struct {
	grpc.ServerStream
	ctx context.Context
	req *rpc.UninstallRequest
}

func (s *uninstallIdentityStream) Context() context.Context { return s.ctx }
func (s *uninstallIdentityStream) Recv() (*rpc.UninstallRequest, error) {
	return s.req, nil
}
func (s *uninstallIdentityStream) Send(*rpc.UninstallResponse) error { return nil }

func newUninstallIdentityAPI(t *testing.T, namespaceUID string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	managerDeleted := &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			if strings.HasSuffix(r.URL.Path, "/apis/apps/v1/namespaces/manager/deployments/"+config.ConfigMapPodTrafficManager) {
				managerDeleted.Store(true)
			}
			_ = json.NewEncoder(w).Encode(&metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
			return
		}
		var object any
		switch r.URL.Path {
		case "/api/v1/namespaces/manager/pods":
			object = &v1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}, Items: []v1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "manager", Labels: map[string]string{"app": config.ConfigMapPodTrafficManager}},
				Status: v1.PodStatus{
					Phase:             v1.PodRunning,
					Conditions:        []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					ContainerStatuses: []v1.ContainerStatus{{Ready: true}},
				},
			}}}
		case "/api/v1/namespaces/manager/configmaps/" + config.ConfigMapPodTrafficManager:
			object = &v1.ConfigMap{TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"}, ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "manager"}}
		case "/api/v1/namespaces/manager":
			object = &v1.Namespace{TypeMeta: metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"}, ObjectMeta: metav1.ObjectMeta{Name: "manager", UID: types.UID(namespaceUID)}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(object)
	}))
	t.Cleanup(server.Close)
	return server, managerDeleted
}

func uninstallIdentityKubeconfig(server string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
contexts:
- name: context
  context:
    cluster: cluster
    user: user
    namespace: manager
current-context: context
users:
- name: user
  user:
    token: test-token
`, server)
}
