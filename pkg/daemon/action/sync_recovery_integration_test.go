package action

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// syncRecoveryEnv drives the real Sync/Unsync RPCs and lifecycle Manager while
// its HTTP API retains actual clone objects for the real Runtime delete path.
type syncRecoveryEnv struct {
	t          *testing.T
	store      *actionSyncStore
	manager    *lifecycle.Manager
	svr        *Server
	control    *handler.ConnectOptions
	kubeconfig []byte
	cluster    *httptest.Server

	mu               sync.Mutex
	clones           map[string]*appsv1.Deployment
	routes           map[string]bool
	events           []string
	ensureCloneCalls map[string]int
	ensureRouteCalls map[string]int
	deleteRouteCalls map[string]int
	failEnsureClone  map[string]bool
	failEnsureRoute  map[string]bool
	failDeleteRoute  map[string]bool
	failDeleteClone  map[string]bool
}

func newSyncRecoveryEnv(t *testing.T) *syncRecoveryEnv {
	t.Helper()
	saveRestoreDB(t)
	env := &syncRecoveryEnv{
		t: t, store: &actionSyncStore{state: lifecycle.NewState()},
		clones: map[string]*appsv1.Deployment{}, routes: map[string]bool{},
		ensureCloneCalls: map[string]int{}, ensureRouteCalls: map[string]int{}, deleteRouteCalls: map[string]int{},
		failEnsureClone: map[string]bool{}, failEnsureRoute: map[string]bool{}, failDeleteRoute: map[string]bool{}, failDeleteClone: map[string]bool{},
	}
	env.cluster = httptest.NewServer(http.HandlerFunc(env.serveKubernetes))
	t.Cleanup(env.cluster.Close)
	env.kubeconfig = []byte(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: ` + env.cluster.URL + `
contexts:
- name: context
  context:
    cluster: cluster
    namespace: work
current-context: context
`)
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: actionSyncConnectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: actionSyncConnectionID}
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: string(env.kubeconfig)})
	connectionPayload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: raw, ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive,
			DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: connectionPayload},
		}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hooks := resourceadapter.SyncHooks{
		EnsureClone: env.ensureClone,
		EnsureRoute: env.ensureRoute,
		DeleteRoute: env.deleteRoute,
		DeleteClone: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			return env.svr.deleteSyncClone(ctx, record)
		},
		StopWorkers: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := actionSyncPayload(t, record)
			env.record("stop:" + payload.Source)
			return env.svr.stopSyncWorkers(ctx, record)
		},
		Observe: env.observe,
	}
	env.manager = lifecycle.NewManager(env.store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindSyncSession: resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:   resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:   resourceadapter.SyncRouteAdapter{Hooks: hooks},
	})
	env.control = &handler.ConnectOptions{ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner", RequestRaw: raw}
	env.svr = env.newServer(env.control)
	return env
}

func (e *syncRecoveryEnv) newServer(control *handler.ConnectOptions) *Server {
	logFile := &lumberjack.Logger{Filename: filepath.Join(e.t.TempDir(), "sync-recovery.log")}
	e.t.Cleanup(func() { _ = logFile.Close() })
	return &Server{
		LogFile: logFile, registry: connectionRegistry{list: []handler.Connection{control}, currentID: actionSyncConnectionID},
		resources: e.manager, resourceStore: e.store,
		GetClient: func(bool) (rpc.DaemonClient, error) { return &actionSyncPeer{}, nil },
		resolveSyncSource: func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
			return source, "uid-" + source, nil
		},
	}
}

func (e *syncRecoveryEnv) sync(workloads ...string) error {
	return e.svr.Sync(&actionSyncServer{ctx: context.Background(), req: &rpc.SyncRequest{
		Namespace: "work", Workloads: workloads, KubeconfigBytes: string(e.kubeconfig), LocalDir: "/local", RemoteDir: "/remote",
	}})
}

func (e *syncRecoveryEnv) unsync(workloads ...string) error {
	return e.svr.Unsync(&actionUnsyncServer{ctx: context.Background(), req: &rpc.UnsyncRequest{Workloads: workloads}})
}

func (e *syncRecoveryEnv) restartWithoutSyncthing() {
	e.t.Helper()
	e.restartFromPersistedState()
}

func (e *syncRecoveryEnv) restartStoreOnly() {
	e.t.Helper()
	if err := os.Remove(config.GetDBPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		e.t.Fatal(err)
	}
	e.restartFromPersistedState()
}

func (e *syncRecoveryEnv) restartFromPersistedState() {
	e.t.Helper()
	next := &Server{LogFile: &lumberjack.Logger{Filename: filepath.Join(e.t.TempDir(), "sync-restart.log")}, resources: e.manager, resourceStore: e.store}
	e.t.Cleanup(func() { _ = next.LogFile.Close() })
	peer := &metadataRestorePeer{svr: next}
	client := recoveryGRPCClient(e.t, peer)
	next.GetClient = func(bool) (rpc.DaemonClient, error) { return client, nil }
	next.resolveSyncSource = e.svr.resolveSyncSource
	e.svr = next
	next.RestoreAndReconcile(context.Background())
	connection, _ := next.registry.find(actionSyncConnectionID)
	e.control, _ = connection.(*handler.ConnectOptions)
}

func (e *syncRecoveryEnv) sessionCount() int {
	if e.control == nil {
		return 0
	}
	return len(e.control.GetSyncSessions())
}

func (e *syncRecoveryEnv) sessionRecords() []*lifecycle.ResourceRecord {
	snapshot := e.manager.Snapshot()
	var records []*lifecycle.ResourceRecord
	for _, key := range snapshot.SortedKeys() {
		if key.Kind == lifecycle.KindSyncSession && snapshot.Resources[key].Phase != lifecycle.PhaseRemoved {
			records = append(records, snapshot.Resources[key])
		}
	}
	return records
}

func (e *syncRecoveryEnv) ensureClone(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	payload := actionSyncPayload(e.t, record)
	runtime := e.svr.getSyncRuntime(payload.SessionID)
	if runtime == nil || runtime.options.ConnectionID != actionSyncConnectionID || runtime.options.SyncSessionID != payload.SessionID || runtime.options.OwnerID != "owner" {
		e.t.Errorf("sync clone ownership was not propagated: runtime=%+v", runtime)
	}
	name := strings.TrimPrefix(payload.Source, "deployments/") + "-sync"
	target := "deployments/" + name
	e.mu.Lock()
	e.ensureCloneCalls[payload.Source]++
	e.clones[target] = &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{
		Namespace: payload.WorkloadNamespace, Name: name, UID: types.UID("clone-" + payload.SourceUID), Labels: map[string]string{
			config.ManageBy: config.ConfigMapPodTrafficManager, "owner-ref": name, "origin-workload": strings.TrimPrefix(payload.Source, "deployments/"),
		},
	}}
	e.mu.Unlock()
	e.record("ensure-clone:" + payload.Source)
	e.record("worker:" + payload.Source)
	observation := lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: payload.WorkloadNamespace, Name: name, UID: "clone-" + payload.SourceUID, Path: target}, Health: lifecycle.HealthHealthy}
	if e.failEnsureClone[payload.Source] {
		return observation, errors.New("injected crash after clone creation")
	}
	return observation, nil
}

func (e *syncRecoveryEnv) ensureRoute(_ context.Context, record *lifecycle.ResourceRecord) error {
	payload := actionSyncPayload(e.t, record)
	e.mu.Lock()
	e.ensureRouteCalls[payload.Source]++
	e.routes[payload.Source] = true
	e.mu.Unlock()
	e.record("ensure-route:" + payload.Source)
	if e.failEnsureRoute[payload.Source] {
		return errors.New("injected crash after route publication")
	}
	return nil
}

func (e *syncRecoveryEnv) deleteRoute(_ context.Context, record *lifecycle.ResourceRecord) error {
	payload := actionSyncPayload(e.t, record)
	e.mu.Lock()
	e.deleteRouteCalls[payload.Source]++
	delete(e.routes, payload.Source)
	e.mu.Unlock()
	e.record("delete-route:" + payload.Source)
	if e.failDeleteRoute[payload.Source] {
		return errors.New("injected crash after route deletion")
	}
	return nil
}

func (e *syncRecoveryEnv) observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	payload := actionSyncPayload(e.t, record)
	e.record("observe:" + string(record.Key.Kind) + ":" + payload.Source)
	e.mu.Lock()
	defer e.mu.Unlock()
	if record.Key.Kind == lifecycle.KindSyncClone {
		if e.clones[record.ObjectRef.Path] == nil {
			return lifecycle.Observation{ObjectRef: record.ObjectRef}, apierrors.NewNotFound(appsv1.Resource("deployments"), record.ObjectRef.Name)
		}
	}
	if record.Key.Kind == lifecycle.KindSyncRoute && !e.routes[payload.Source] {
		return lifecycle.Observation{ObjectRef: record.ObjectRef}, apierrors.NewNotFound(appsv1.Resource("deployments"), payload.Source)
	}
	return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: lifecycle.HealthHealthy}, nil
}

func (e *syncRecoveryEnv) serveKubernetes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api":
		writeActionSyncJSON(w, metav1.APIVersions{Versions: []string{"v1"}})
		return
	case "/api/v1":
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "v1"})
		return
	case "/apis":
		writeActionSyncJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
		return
	case "/apis/apps/v1":
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
		return
	}
	const prefix = "/apis/apps/v1/namespaces/work/deployments/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	target := "deployments/" + strings.TrimPrefix(r.URL.Path, prefix)
	e.mu.Lock()
	clone := e.clones[target]
	var source string
	if clone != nil {
		source = "deployments/" + clone.Labels["origin-workload"]
	}
	failDelete := e.failDeleteClone[source]
	e.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if clone == nil {
			http.Error(w, "clone not found", http.StatusNotFound)
			return
		}
		writeActionSyncJSON(w, clone)
	case http.MethodDelete:
		if clone == nil {
			http.Error(w, "clone not found", http.StatusNotFound)
			return
		}
		e.record("delete-clone:" + source)
		e.mu.Lock()
		delete(e.clones, target)
		e.mu.Unlock()
		if failDelete {
			http.Error(w, "injected crash after clone deletion", http.StatusInternalServerError)
			return
		}
		writeActionSyncJSON(w, metav1.Status{Status: metav1.StatusSuccess})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (e *syncRecoveryEnv) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *syncRecoveryEnv) eventCount(event string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	count := 0
	for _, candidate := range e.events {
		if candidate == event {
			count++
		}
	}
	return count
}

func (e *syncRecoveryEnv) cloneExists(source string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.clones["deployments/"+strings.TrimPrefix(source, "deployments/")+"-sync"] != nil
}

func (e *syncRecoveryEnv) routeExists(source string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.routes[source]
}

func (e *syncRecoveryEnv) eventsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func TestSyncRecoveryRetainsCloneDeletionOwnership(t *testing.T) {
	env := newSyncRecoveryEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	workersBefore := env.eventCount("worker:deployments/a") + env.eventCount("worker:deployments/b")
	env.restartWithoutSyncthing()
	if got := env.sessionCount(); got != 2 {
		t.Fatalf("restored sessions=%d", got)
	}
	if got := len(env.sessionRecords()); got != 2 {
		t.Fatalf("restored session records=%d", got)
	}
	for _, state := range env.sessionRecords() {
		if state.Health != lifecycle.HealthUnhealthy || state.Phase != lifecycle.PhaseActive {
			t.Fatalf("state=%+v", state)
		}
	}
	for _, source := range []string{"deployments/a", "deployments/b"} {
		if env.eventCount("observe:SyncClone:"+source) != 1 || env.eventCount("observe:SyncRoute:"+source) != 1 {
			t.Fatalf("restart did not observe clone and route for %s: %v", source, env.eventsSnapshot())
		}
		if got := env.ensureCloneCalls[source]; got != 1 {
			t.Fatalf("restart recreated %s clone %d times", source, got)
		}
	}
	if got := env.eventCount("worker:deployments/a") + env.eventCount("worker:deployments/b"); got != workersBefore {
		t.Fatalf("restart started Syncthing workers: before=%d after=%d", workersBefore, got)
	}
	for id, options := range env.control.GetSyncSessions() {
		if options.GetFactory() == nil || options.GetClientset() == nil || env.svr.getSyncRuntime(id) == nil {
			t.Fatalf("session %s lost deletion runtime ownership", id)
		}
		if options.GetSyncthingGUIAddr() != "" {
			t.Fatalf("session %s unexpectedly restored a Syncthing worker", id)
		}
	}

	if err := env.unsync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	if env.sessionCount() != 1 || env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/b")] == nil {
		t.Fatal("partial recovery cleanup removed the wrong session")
	}
	if env.cloneExists("deployments/a") || env.routeExists("deployments/a") {
		t.Fatal("unsync A did not remove its real clone and route")
	}
	if !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") {
		t.Fatal("unsync A affected B")
	}

	if err := env.unsync("deployments/b"); err != nil {
		t.Fatal(err)
	}
	if env.sessionCount() != 0 || env.cloneExists("deployments/b") || env.routeExists("deployments/b") {
		t.Fatal("Manager did not clean remaining session B")
	}
}

func TestFinalReviewRecoveredSyncUsesRetainedSSHResolvedFactory(t *testing.T) {
	env := newSyncRecoveryEnv(t)
	if err := env.sync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	originalKubeconfig := strings.Replace(string(env.kubeconfig), env.cluster.URL, "http://127.0.0.1:1", 1)
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{
		ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: originalKubeconfig,
	})
	control := &handler.ConnectOptions{
		ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner", RequestRaw: raw,
	}
	// The retained control Factory represents the live SSH-rewritten endpoint.
	if err := control.InitClient(util.InitFactoryByBytes(env.kubeconfig, "work")); err != nil {
		t.Fatal(err)
	}
	next := env.newServer(control)
	if err := next.restoreSyncRuntimes(context.Background()); err != nil {
		t.Fatal(err)
	}
	env.svr = next
	env.control = control
	options := control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")]
	if options == nil {
		t.Fatal("recovered sync session is missing")
	}
	restConfig, err := options.GetFactory().ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	if restConfig.Host != env.cluster.URL {
		t.Fatalf("recovered sync endpoint = %q, want retained SSH endpoint %q", restConfig.Host, env.cluster.URL)
	}
	if err = env.unsync("deployments/a"); err != nil {
		t.Fatalf("unsync through retained SSH endpoint: %v", err)
	}
	if env.cloneExists("deployments/a") {
		t.Fatal("unsync left the clone behind")
	}
}

func TestSyncRecoveryStoreOnlyLegacyMultiSourceIsolation(t *testing.T) {
	env := newSyncRecoveryEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	allTargets := map[string]string{"deployments/a": "deployments/a-sync", "deployments/b": "deployments/b-sync"}
	if err := env.store.Update(func(state *lifecycle.State) error {
		for _, key := range state.SortedKeys() {
			if key.Kind != lifecycle.KindSyncSession {
				continue
			}
			payload := actionSyncPayload(t, state.Resources[key])
			// Legacy migration retained the complete historical map in every
			// per-source payload; recovery must not copy that map into each runtime.
			payload.TargetWorkloadNames = allTargets
			payload.Workloads = []string{"deployments/a", "deployments/b"}
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			state.Resources[key].DomainRef.Payload = raw
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.restartStoreOnly()
	if got := env.sessionCount(); got != 2 {
		t.Fatalf("store-only restored sessions=%d", got)
	}
	if err := env.unsync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	if env.cloneExists("deployments/a") {
		t.Fatal("unsync A retained its clone")
	}
	if !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") || env.sessionCount() != 1 {
		t.Fatal("store-only legacy unsync A affected B")
	}
}

func TestSyncRecoveryCanonicalLegacyCloneRefWithoutCloneChild(t *testing.T) {
	env := newSyncRecoveryEnv(t)
	if err := env.sync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")
	if err := env.store.Update(func(state *lifecycle.State) error {
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
		payload := actionSyncPayload(t, state.Resources[sessionKey])
		payload.TargetWorkloadNames = map[string]string{}
		payload.CloneRef = lifecycle.ObjectRef{Namespace: "work", Name: "deployments/a-sync"}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		state.Resources[sessionKey].DomainRef.Payload = raw
		delete(state.Resources, lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID})
		delete(state.Resources, lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.restartStoreOnly()
	options := env.control.GetSyncSessions()[sessionID]
	if options == nil {
		t.Fatal("legacy CloneRef-only session was not restored")
	}
	if got := options.TargetWorkloadNames["deployments/a"]; got != "deployments/a-sync" {
		t.Fatalf("normalized clone target=%q", got)
	}
	if err := env.unsync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	if env.cloneExists("deployments/a") || env.sessionCount() != 0 {
		t.Fatal("legacy CloneRef cleanup did not delete the actual clone")
	}
}

func TestSyncRecoveryCrashMatrix(t *testing.T) {
	t.Run("EnsureClone retains no duplicate and preserves B", func(t *testing.T) {
		env := newSyncRecoveryEnv(t)
		if err := env.sync("deployments/b"); err != nil {
			t.Fatal(err)
		}
		env.failEnsureClone["deployments/a"] = true
		if err := env.sync("deployments/a"); err == nil {
			t.Fatal("expected clone crash")
		}
		env.restartWithoutSyncthing()
		if got := env.ensureCloneCalls["deployments/a"]; got != 1 {
			t.Fatalf("recovery created duplicate clones: %d", got)
		}
		if env.cloneExists("deployments/a") || env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] != nil {
			t.Fatal("partial clone was not cleaned after restart")
		}
		if env.sessionCount() != 1 || !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") {
			t.Fatal("A crash recovery affected B")
		}
	})

	t.Run("EnsureRoute retains route ownership and permits a fresh retry", func(t *testing.T) {
		env := newSyncRecoveryEnv(t)
		if err := env.sync("deployments/b"); err != nil {
			t.Fatal(err)
		}
		env.failEnsureRoute["deployments/a"] = true
		if err := env.sync("deployments/a"); err == nil {
			t.Fatal("expected route crash")
		}
		env.restartWithoutSyncthing()
		if env.routeExists("deployments/a") || env.cloneExists("deployments/a") {
			t.Fatal("restart lost partial route/clone cleanup ownership")
		}
		env.failEnsureRoute["deployments/a"] = false
		env.svr.GetClient = func(bool) (rpc.DaemonClient, error) { return &actionSyncPeer{}, nil }
		if err := env.sync("deployments/a"); err != nil {
			t.Fatalf("retry route after restart: %v", err)
		}
		if got := env.ensureRouteCalls["deployments/a"]; got != 2 {
			t.Fatalf("route ensure calls=%d, want failure plus retry", got)
		}
		if !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") {
			t.Fatal("A route retry affected B")
		}
	})

	t.Run("DeleteRoute crash retries before clone deletion", func(t *testing.T) {
		env := newSyncRecoveryEnv(t)
		if err := env.sync("deployments/a", "deployments/b"); err != nil {
			t.Fatal(err)
		}
		env.failDeleteRoute["deployments/a"] = true
		if err := env.unsync("deployments/a"); err == nil {
			t.Fatal("expected route deletion crash")
		}
		env.failDeleteRoute["deployments/a"] = false
		before := len(env.eventsSnapshot())
		env.restartWithoutSyncthing()
		if got := env.deleteRouteCalls["deployments/a"]; got != 2 {
			t.Fatalf("route delete calls=%d, want crash plus retry", got)
		}
		assertActionEventOrder(t, env.eventsSnapshot()[before:], "delete-route:deployments/a", "delete-clone:deployments/a", "stop:deployments/a")
		if env.cloneExists("deployments/a") || env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] != nil {
			t.Fatal("route crash retry did not converge")
		}
		if !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") {
			t.Fatal("A deletion retry affected B")
		}
	})

	t.Run("DeleteClone crash converges on NotFound", func(t *testing.T) {
		env := newSyncRecoveryEnv(t)
		if err := env.sync("deployments/a", "deployments/b"); err != nil {
			t.Fatal(err)
		}
		env.failDeleteClone["deployments/a"] = true
		if err := env.unsync("deployments/a"); err == nil {
			t.Fatal("expected clone deletion crash")
		}
		env.restartWithoutSyncthing()
		if env.cloneExists("deployments/a") || env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] != nil {
			t.Fatal("deleted clone did not converge through NotFound")
		}
		if env.sessionCount() != 1 || !env.cloneExists("deployments/b") || !env.routeExists("deployments/b") {
			t.Fatal("A NotFound recovery affected B")
		}
	})
}

type productionRecoveryObserverEnv struct {
	svr          *Server
	sessionKey   lifecycle.ResourceKey
	cloneKey     lifecycle.ResourceKey
	objectRef    lifecycle.ObjectRef
	podListCalls *int
}

func newProductionRecoveryObserverEnv(t *testing.T, cloneHandler http.HandlerFunc) *productionRecoveryObserverEnv {
	t.Helper()
	saveRestoreDB(t)
	var podListCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIVersions{Versions: []string{"v1"}})
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", Namespaced: true, Kind: "Pod"}}})
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
	})
	mux.HandleFunc("/apis/apps/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
	})
	if cloneHandler == nil {
		cloneHandler = func(w http.ResponseWriter, _ *http.Request) {
			writeActionSyncJSON(w, &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{
				Namespace: "work", Name: "a-sync", UID: types.UID("clone-uid"), Labels: map[string]string{
					config.ManageBy: config.ConfigMapPodTrafficManager, "owner-ref": "a-sync", "origin-workload": "a",
				},
			}})
		}
	}
	mux.HandleFunc("/apis/apps/v1/namespaces/work/deployments/a-sync", cloneHandler)
	mux.HandleFunc("/api/v1/namespaces/work/pods", func(w http.ResponseWriter, _ *http.Request) {
		podListCalls++
		writeActionSyncJSON(w, &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	kubeconfig := `apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: ` + server.URL + `
contexts:
- name: context
  context:
    cluster: cluster
    namespace: work
current-context: context
`
	connectionID := actionSyncConnectionID
	sessionID := lifecycle.StableID(connectionID, "work", "deployments/a")
	payload, err := json.Marshal(lifecyclestore.SyncPayload{
		WorkloadNamespace: "work", Workloads: []string{"deployments/a"}, Source: "deployments/a", SourceUID: "source-uid", SessionID: sessionID,
		TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync"},
	})
	if err != nil {
		t.Fatal(err)
	}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	objectRef := lifecycle.ObjectRef{Namespace: "work", Name: "a-sync", UID: "clone-uid", Path: "deployments/a-sync"}
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{ConnectionID: connectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: kubeconfig})
	connectionPayload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: raw, ConnectionID: connectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := lifecyclestore.Open(config.GetLifecycleStorePath())
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive,
			DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: connectionPayload},
		}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		state.Resources[sessionKey] = &lifecycle.ResourceRecord{Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive, Health: lifecycle.HealthHealthy, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: lifecycle.DomainRef{Type: "sync", Version: 1, Payload: payload}}
		state.Resources[cloneKey] = &lifecycle.ResourceRecord{Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Phase: lifecycle.PhaseActive, Health: lifecycle.HealthHealthy, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: lifecycle.DomainRef{Type: "sync", Version: 1, Payload: payload}, ObjectRef: objectRef}
		state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}] = &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey}, Phase: lifecycle.PhaseActive, Health: lifecycle.HealthHealthy, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: lifecycle.DomainRef{Type: "sync", Version: 1, Payload: payload}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(&Config{SchemaVersion: currentConfigSchemaVersion, SecondaryConnect: []*connectionRecord{{ConnectionID: connectionID, OwnerID: "owner", RequestRaw: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	writeDBFile(t, encoded)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "production-observer.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{LogFile: logFile}
	peer := &metadataRestorePeer{svr: svr}
	client := recoveryGRPCClient(t, peer)
	svr.GetClient = func(bool) (rpc.DaemonClient, error) { return client, nil }
	return &productionRecoveryObserverEnv{svr: svr, sessionKey: sessionKey, cloneKey: cloneKey, objectRef: objectRef, podListCalls: &podListCalls}
}

func TestSyncRecoveryProductionObserverNoReadyPodsReturnsPromptly(t *testing.T) {
	env := newProductionRecoveryObserverEnv(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	started := time.Now()
	env.svr.RestoreAndReconcile(ctx)
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("restart observation waited for Ready pods instead of returning promptly: %v", elapsed)
	}
	if *env.podListCalls != 1 {
		t.Fatalf("restart pod List calls=%d, want one nonblocking observation", *env.podListCalls)
	}
	got := env.svr.resources.Snapshot().Resources[env.sessionKey]
	if got == nil || got.Phase != lifecycle.PhaseActive || got.Health != lifecycle.HealthUnhealthy {
		t.Fatalf("observed session=%+v, want Active/Unhealthy", got)
	}
}

func TestSyncRecoveryProductionObserverBlockingCloneGetHonorsContext(t *testing.T) {
	cloneGetStarted := make(chan struct{})
	releaseCloneGet := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCloneGet) }) }
	defer release()
	env := newProductionRecoveryObserverEnv(t, func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(cloneGetStarted) })
		select {
		case <-r.Context().Done():
			return
		case <-releaseCloneGet:
			http.Error(w, "released broken request", http.StatusInternalServerError)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	started := time.Now()
	go func() {
		env.svr.RestoreAndReconcile(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		// The old builder used context.TODO for discovery/GET. Release its HTTP
		// handler and join recovery before reporting the regression.
		release()
		<-done
		t.Fatal("blocking clone retrieval ignored the recovery context")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("blocking clone retrieval returned too late: %v", elapsed)
	}
	select {
	case <-cloneGetStarted:
	default:
		t.Fatal("test did not exercise clone retrieval")
	}
	snapshot := env.svr.resources.Snapshot()
	clone := snapshot.Resources[env.cloneKey]
	if clone == nil || clone.ObjectRef != env.objectRef {
		t.Fatalf("clone ObjectRef changed after canceled observation: %+v", clone)
	}
	session := snapshot.Resources[env.sessionKey]
	if session == nil || session.Phase != lifecycle.PhaseActive || session.Health != lifecycle.HealthUnhealthy || session.LastError == "" {
		t.Fatalf("canceled observation session=%+v, want Active/Unhealthy with retained error", session)
	}
	if *env.podListCalls != 0 {
		t.Fatalf("pod List ran after canceled clone retrieval: %d", *env.podListCalls)
	}
}

func TestSyncRecoveryIncompleteStoreSkipsDestructiveReconcile(t *testing.T) {
	saveRestoreDB(t)
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{ConnectionID: "abc123def456", Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: actionSyncKubeconfig})
	encoded, err := json.Marshal(&Config{SchemaVersion: currentConfigSchemaVersion, SecondaryConnect: []*connectionRecord{{ConnectionID: "abc123def456", RequestRaw: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	writeDBFile(t, encoded)
	storePath := config.GetLifecycleStorePath()
	if err = writeFileAtomically(storePath, []byte("resources: ["), config.FileModePrivateFile); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	peer := &recoveryPeer{state: StatusUnhealthy, connectState: StatusUnhealthy}
	client := recoveryGRPCClient(t, peer)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "incomplete-store.log")}
	defer logFile.Close()
	svr := &Server{LogFile: logFile, GetClient: func(bool) (rpc.DaemonClient, error) { return client, nil }}
	svr.RestoreAndReconcile(context.Background())
	peer.mu.Lock()
	disconnects := peer.disconnectCalls
	peer.mu.Unlock()
	if disconnects != 0 {
		t.Fatalf("incomplete store triggered %d destructive root disconnects", disconnects)
	}
	after, err := os.ReadFile(storePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("incomplete store was rewritten: %q err=%v", after, err)
	}
}
