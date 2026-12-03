package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestDisconnectGraphUsesDependencyOrderAndRetries(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, errors.New("injected clone delete"))

	err := env.Disconnect("conn-a")
	if err == nil {
		t.Fatal("missing partial cleanup error")
	}
	env.AssertEvents("leave-proxy", "leave-sync-route", "delete-sync-clone", "stop-socks", "disconnect-data-plane")
	env.AssertBefore("leave-proxy", "disconnect-data-plane")
	env.AssertBefore("leave-sync-route", "delete-sync-clone")
	env.AssertBefore("leave-sync-route", "disconnect-data-plane")
	env.AssertBefore("stop-socks", "disconnect-data-plane")
	if got := env.ResourcePhase(lifecycle.KindConnection, "conn-a"); got != lifecycle.PhaseCleanupPending {
		t.Fatalf("connection phase = %s, want %s", got, lifecycle.PhaseCleanupPending)
	}
	if got := env.ResourcePhase(lifecycle.KindDataPlane, "conn-a"); got != lifecycle.PhaseRemoved {
		t.Fatalf("data plane phase = %s, want %s after route removal", got, lifecycle.PhaseRemoved)
	}
	if !env.ConnectionExists("conn-a") {
		t.Fatal("partial cleanup discarded the control session retry handle")
	}
	if env.control.GetSyncSessions()[env.sessionID] == nil || env.svr.getSyncRuntime(env.sessionID) == nil {
		t.Fatal("partial cleanup discarded sync runtime metadata")
	}
	if got := env.controlCleanupCalls.Load(); got != 0 {
		t.Fatalf("control cleanup ran %d times while a child was pending", got)
	}

	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, nil)
	if err = env.Disconnect("conn-a"); err != nil {
		t.Fatal(err)
	}
	if env.ConnectionExists("conn-a") {
		t.Fatal("retry did not finish")
	}
	if got := env.controlCleanupCalls.Load(); got != 1 {
		t.Fatalf("control cleanup calls = %d, want exactly one", got)
	}
	if got := env.ResourcePhase(lifecycle.KindTrafficManager, env.managerKey.ID); got != lifecycle.PhaseActive {
		t.Fatalf("shared traffic manager phase = %s, want Active", got)
	}
}

func TestDisconnectKeepsDataPlaneWhenRouteCleanupFails(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-b")
	env.Adapters.SetDeleteError(lifecycle.KindSyncRoute, errors.New("manager unavailable"))

	if err := env.Disconnect("conn-b"); err == nil {
		t.Fatal("missing error")
	}
	env.AssertNotEvent("disconnect-data-plane")
	if got := env.ResourcePhase(lifecycle.KindDataPlane, "conn-b"); got != lifecycle.PhaseActive {
		t.Fatalf("required data plane phase = %s, want Active", got)
	}
	if got := env.ResourcePhase(lifecycle.KindConnection, "conn-b"); got != lifecycle.PhaseCleanupPending {
		t.Fatalf("connection phase = %s, want CleanupPending", got)
	}
	if !env.ConnectionExists("conn-b") || env.svr.getSyncRuntime(env.sessionID) == nil {
		t.Fatal("route failure lost retry runtime metadata")
	}
}

func TestDisconnectGraphAllPersistsPartialSuccess(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	failedRoute := env.addConnectionForPartialDisconnect("conn-b")
	env.Adapters.SetDeleteErrorFor(lifecycle.KindSyncRoute, failedRoute.ID, errors.New("conn-b route cleanup failed"))
	if err := env.svr.OffloadToConfig(); err != nil {
		t.Fatal(err)
	}

	if err := env.DisconnectAll(); err == nil {
		t.Fatal("missing partial disconnect error")
	}
	if env.ConnectionExists("conn-a") {
		t.Fatal("completed connection remains in the runtime registry")
	}
	if !env.ConnectionExists("conn-b") {
		t.Fatal("failed connection lost its runtime retry handle")
	}
	if got := env.ResourcePhase(lifecycle.KindConnection, "conn-b"); got != lifecycle.PhaseCleanupPending {
		t.Fatalf("failed connection phase = %s, want CleanupPending", got)
	}
	ids := persistedConnectionIDs(t)
	if slices.Contains(ids, "conn-a") || !slices.Contains(ids, "conn-b") {
		t.Fatalf("legacy persisted connections = %v, want only failed conn-b", ids)
	}
}

func TestDisconnectGraphRemovesUnpublishedSyncRuntimeAndParent(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-private")
	// A partially-created graph can have private runtime ownership before the
	// public control-session map is published.
	env.control.RemoveSyncSession(env.sessionID)
	runtime := env.svr.getSyncRuntime(env.sessionID)
	if runtime == nil {
		t.Fatal("test runtime was not retained")
	}
	parent := NewSessionLifecycle(nil)
	t.Cleanup(parent.Teardown)
	runtime.parent = parent

	if err := env.Disconnect("conn-private"); err != nil {
		t.Fatal(err)
	}
	if env.ConnectionExists("conn-private") {
		t.Fatal("successful disconnect retained the connection")
	}
	if got := env.svr.getSyncRuntime(env.sessionID); got != nil {
		t.Fatal("successful disconnect retained unpublished sync runtime ownership")
	}
	if parent.Ctx.Err() == nil {
		t.Fatal("successful disconnect retained the shared session/SSH parent")
	}
	if runtime.session.Ctx.Err() == nil {
		t.Fatal("successful disconnect retained the source session")
	}
}

func TestRedirectConnectPublishesThroughConnectionAdapter(t *testing.T) {
	clientset := fake.NewSimpleClientset(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "00000000-0000-0000-0000-abc123def456"}})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		namespace, err := clientset.CoreV1().Namespaces().Get(r.Context(), "default", metav1.GetOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(namespace)
	}))
	t.Cleanup(api.Close)
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
contexts:
- name: ctx
  context:
    cluster: cluster
    user: user
    namespace: default
current-context: ctx
users:
- name: user
  user:
    token: test-token
`, api.URL)
	req := &rpc.ConnectRequest{Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: kubeconfig, OwnerID: "owner-connect"}
	rootClient := recoveryGRPCClient(t, &recoveryPeer{})
	store := &actionSyncStore{state: lifecycle.NewState()}
	svr := &Server{
		resourceStore: store,
		GetClient:     func(bool) (rpc.DaemonClient, error) { return rootClient, nil },
	}
	var publishCalls atomic.Int32
	adapter := ConnectionAdapter{server: svr, publish: func(_ context.Context, operation *controlSessionOperation) error {
		publishCalls.Add(1)
		svr.registry.add(operation.connect, false)
		return operation.resp.Send(&rpc.ConnectResponse{ConnectionID: operation.connect.GetConnectionID()})
	}}
	svr.resources = lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	resp := &fakeConnectServer{ctx: context.Background(), req: req}
	if err := svr.redirectConnectToSudoDaemon(req, resp, logrus.New()); err != nil {
		t.Fatal(err)
	}
	if publishCalls.Load() != 1 {
		t.Fatalf("ConnectionAdapter publish calls = %d, want one", publishCalls.Load())
	}
	connection, _ := svr.registry.find("abc123def456")
	control, ok := connection.(*handler.ConnectOptions)
	if !ok || control.GetOwnerID() != req.GetOwnerID() || control.GetManagerNamespace() != req.GetManagerNamespace() {
		t.Fatalf("published control identity changed: %+v", connection)
	}
	record := store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "abc123def456"}]
	if record == nil || record.Phase != lifecycle.PhaseActive {
		t.Fatalf("connection lifecycle record = %+v", record)
	}
	var payload lifecyclestore.ConnectionPayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.OwnerID != "owner-connect" || payload.ConnectionID != "abc123def456" || payload.ManagerNamespace != "default" || len(payload.RequestRaw) == 0 {
		t.Fatalf("connection payload lost identity or retry metadata: %+v", payload)
	}
}

func TestConnectionAdapterEnsurePublishesGraphAndObservation(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	control := &handler.ConnectOptions{
		ConnectionID: "conn-ensure", OwnerID: "owner-ensure", ManagerNamespace: "manager", WorkloadNamespace: "work",
		SshHosts: []net.IP{net.ParseIP("192.0.2.1")}, SocksListenAddr: "127.0.0.1:1080",
	}
	svr := &Server{
		registry: connectionRegistry{}, resourceStore: store,
		sudoHealth: map[string]tunIP{"conn-ensure": {v4: "198.18.0.2", v6: "fd00::2", status: StatusOk}},
	}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	operation := &controlSessionOperation{connect: control}
	var publishCalls atomic.Int32
	adapter := ConnectionAdapter{
		server: svr,
		publish: func(context.Context, *controlSessionOperation) error {
			publishCalls.Add(1)
			svr.registry.add(control, false)
			return nil
		},
	}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.ConnectionID}
	record := lifecycle.ResourceRecord{
		Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, RecoveryPolicy: lifecycle.Recreate,
	}
	observation, err := manager.Ensure(withControlSessionOperation(context.Background(), operation), record)
	if err != nil {
		t.Fatal(err)
	}
	if err = svr.selectConnection(control); err != nil {
		t.Fatal(err)
	}
	if publishCalls.Load() != 1 {
		t.Fatalf("publish calls = %d, want one", publishCalls.Load())
	}
	if observation.ObjectRef.Name != control.ConnectionID || observation.Health != lifecycle.HealthHealthy {
		t.Fatalf("observation = %+v", observation)
	}
	for key, want := range map[string]string{
		"ConnectionID": "conn-ensure", "OwnerID": "owner-ensure", "TUNIPv4": "198.18.0.2", "TUNIPv6": "fd00::2", "SSHHosts": "192.0.2.1",
	} {
		if got := observation.Attributes[key]; got != want {
			t.Fatalf("observation attribute %s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []lifecycle.ResourceKey{
		connectionKey,
		{Kind: lifecycle.KindDataPlane, ID: control.ConnectionID},
		{Kind: lifecycle.KindManagedSOCKS, ID: control.ConnectionID},
	} {
		if stored := store.Snapshot().Resources[key]; stored == nil || stored.Phase != lifecycle.PhaseActive {
			t.Fatalf("published resource %s = %+v", key.String(), stored)
		}
	}
	if stored := store.Snapshot().Resources[managerKey]; stored == nil || stored.Phase != lifecycle.PhaseActive {
		t.Fatal("connection publication deleted or replaced the shared traffic manager")
	}
	if current := store.Snapshot().CurrentConnectionID; current != control.ConnectionID {
		t.Fatalf("persisted current connection = %q, want newly published %q", current, control.ConnectionID)
	}
	if current, _ := svr.registry.find(control.ConnectionID); current != control {
		t.Fatal("publication did not retain the real control session")
	}
}

func TestConnectionAdapterEnsureFailureRetainsRootCleanupReference(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	control := &handler.ConnectOptions{ConnectionID: "conn-partial", OwnerID: "owner-partial", ManagerNamespace: "manager", WorkloadNamespace: "work"}
	svr := &Server{resourceStore: store}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	publishErr := errors.New("response stream failed after root connect")
	adapter := ConnectionAdapter{server: svr, publish: func(context.Context, *controlSessionOperation) error { return publishErr }}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.ConnectionID}
	operation := &controlSessionOperation{connect: control}
	_, err := manager.Ensure(withControlSessionOperation(context.Background(), operation), lifecycle.ResourceRecord{
		Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, RecoveryPolicy: lifecycle.Recreate,
	})
	if !errors.Is(err, publishErr) {
		t.Fatalf("ensure error = %v, want publish sentinel", err)
	}
	if current := store.Snapshot().CurrentConnectionID; current != "" {
		t.Fatalf("failed publication selected connection %q", current)
	}
	if record := store.Snapshot().Resources[connectionKey]; record == nil || record.Phase != lifecycle.PhaseCleanupPending {
		t.Fatalf("partial connection record = %+v", record)
	}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: control.ConnectionID}
	if record := store.Snapshot().Resources[dataPlaneKey]; record == nil || record.Phase != lifecycle.PhaseActive {
		t.Fatalf("partial root cleanup reference = %+v", record)
	}
}

func TestDisconnectTargetsAllPrecedesConnectionID(t *testing.T) {
	svr := &Server{registry: connectionRegistry{list: []handler.Connection{
		&handler.ConnectOptions{ConnectionID: "conn-a"}, &handler.ConnectOptions{ConnectionID: "conn-b"},
	}}}
	all, id := true, "conn-a"
	targets, err := svr.disconnectTargets(context.Background(), &rpc.DisconnectRequest{All: &all, ConnectionID: &id})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(targets, []string{"conn-a", "conn-b"}) {
		t.Fatalf("targets = %v, want all connections", targets)
	}
}

func TestProductionLifecycleAdaptersCoverConnectionGraph(t *testing.T) {
	svr := &Server{}
	adapters := svr.lifecycleAdapters()
	for _, kind := range []lifecycle.Kind{
		lifecycle.KindConnection, lifecycle.KindDataPlane, lifecycle.KindProxyAttachment, lifecycle.KindManagedSOCKS,
		lifecycle.KindRoute, lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute, lifecycle.KindTrafficManager,
	} {
		if adapters[kind] == nil {
			t.Errorf("production adapter %s is not registered", kind)
		}
	}
}

func TestProductionRootAdapterResolvesClientAtDelete(t *testing.T) {
	env := &disconnectGraphEnv{t: t}
	rootClient := recoveryGRPCClient(t, &disconnectGraphRoot{env: env})
	svr := &Server{GetClient: func(bool) (rpc.DaemonClient, error) { return rootClient, nil }}
	store := &actionSyncStore{state: lifecycle.NewState()}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "lazy-root"}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	manager := lifecycle.NewManager(store, svr.lifecycleAdapters())
	if err := manager.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	env.AssertEvents("disconnect-data-plane")
	if got := store.Snapshot().Resources[key].Phase; got != lifecycle.PhaseRemoved {
		t.Fatalf("root data plane phase = %s", got)
	}
}

func TestRootDisconnectReturnsCleanupFailureWithoutUserStore(t *testing.T) {
	cleanupErr := errors.New("root cleanup failed")
	failed := &handler.DataSession{ConnectionID: "root-failed"}
	failed.AddRollbackFunc(func() error { return cleanupErr })
	remaining := &handler.DataSession{ConnectionID: "root-remaining"}
	storeOpened := false
	svr := &Server{
		IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root.log")},
		registry: connectionRegistry{list: []handler.Connection{failed, remaining}, currentID: failed.ConnectionID},
		openResourceStore: func() (lifecycle.Store, error) {
			storeOpened = true
			return nil, errors.New("root must not open user store")
		},
	}
	t.Cleanup(func() { _ = svr.LogFile.Close() })
	connectionID := failed.ConnectionID
	err := svr.Disconnect(&disconnectGraphStream{ctx: context.Background(), req: &rpc.DisconnectRequest{ConnectionID: &connectionID}})
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("root disconnect error = %v, want cleanup sentinel", err)
	}
	if storeOpened {
		t.Fatal("root disconnect opened the user lifecycle store")
	}
	if current, _ := svr.registry.find(failed.ConnectionID); current != failed {
		t.Fatal("failed root cleanup lost its DataSession retry handle")
	}
	if current, _ := svr.registry.find(remaining.ConnectionID); current != remaining {
		t.Fatal("root failure removed an unrelated data session")
	}
}

type disconnectGraphEnv struct {
	t                   *testing.T
	svr                 *Server
	store               lifecycle.Store
	storePath           string
	control             *handler.ConnectOptions
	Adapters            *disconnectGraphAdapters
	sessionID           string
	managerKey          lifecycle.ResourceKey
	controlCleanupCalls atomic.Int32

	mu     sync.Mutex
	events []string
}

type disconnectGraphAdapters struct {
	mu             sync.Mutex
	deleteError    map[lifecycle.Kind]error
	deleteErrorFor map[lifecycle.ResourceKey]error
}

func (a *disconnectGraphAdapters) SetDeleteError(kind lifecycle.Kind, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		delete(a.deleteError, kind)
		return
	}
	a.deleteError[kind] = err
}

func (a *disconnectGraphAdapters) SetDeleteErrorFor(kind lifecycle.Kind, id string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := lifecycle.ResourceKey{Kind: kind, ID: id}
	if err == nil {
		delete(a.deleteErrorFor, key)
		return
	}
	a.deleteErrorFor[key] = err
}

func (a *disconnectGraphAdapters) deleteFailure(key lifecycle.ResourceKey) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.deleteErrorFor[key]; err != nil {
		return err
	}
	return a.deleteError[key.Kind]
}

type disconnectGraphAdapter struct {
	lifecycle.Adapter
	env *disconnectGraphEnv
}

func (a disconnectGraphAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	err := a.Adapter.Delete(ctx, record)
	if injected := a.env.Adapters.deleteFailure(record.Key); injected != nil {
		return injected
	}
	return err
}

type disconnectGraphRoot struct {
	rpc.UnimplementedDaemonServer
	env *disconnectGraphEnv
}

func (r *disconnectGraphRoot) Disconnect(stream rpc.Daemon_DisconnectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if req.GetConnectionID() == "" || req.GetAll() {
		return fmt.Errorf("root disconnect must target one connection: %v", req)
	}
	r.env.record("disconnect-data-plane")
	return stream.Send(&rpc.DisconnectResponse{Message: "root disconnected"})
}

type disconnectGraphStream struct {
	grpc.ServerStream
	ctx      context.Context
	req      *rpc.DisconnectRequest
	received bool
	sent     []*rpc.DisconnectResponse
}

func (s *disconnectGraphStream) Context() context.Context { return s.ctx }
func (s *disconnectGraphStream) Send(response *rpc.DisconnectResponse) error {
	s.sent = append(s.sent, response)
	return nil
}
func (s *disconnectGraphStream) SendMsg(message any) error {
	return s.Send(message.(*rpc.DisconnectResponse))
}
func (s *disconnectGraphStream) Recv() (*rpc.DisconnectRequest, error) {
	if s.received {
		return nil, errors.New("disconnect request received more than once")
	}
	s.received = true
	return s.req, nil
}

func newConnectedSyncEnv(t *testing.T, connectionID string) *disconnectGraphEnv {
	t.Helper()
	preserveDBFile(t)
	storePath := filepath.Join(t.TempDir(), "resources.yaml")
	store, err := lifecyclestore.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "daemon.log")}
	t.Cleanup(func() { _ = logFile.Close() })

	env := &disconnectGraphEnv{
		t: t, store: store, storePath: storePath, sessionID: lifecycle.StableID(connectionID, "deployments/web"),
		managerKey: lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager},
		Adapters:   &disconnectGraphAdapters{deleteError: map[lifecycle.Kind]error{}, deleteErrorFor: map[lifecycle.ResourceKey]error{}},
	}
	control := &handler.ConnectOptions{
		ConnectionID: connectionID, OwnerID: "owner-" + connectionID,
		ManagerNamespace: "manager", WorkloadNamespace: "work",
	}
	control.AddRollbackFunc(func() error {
		env.controlCleanupCalls.Add(1)
		env.record("cleanup-control")
		return nil
	})
	control.ReplaceSocksStop(func() { env.record("stop-socks") })
	env.control = control
	env.svr = &Server{
		LogFile:       logFile,
		registry:      connectionRegistry{list: []handler.Connection{control}, currentID: connectionID},
		resourceStore: store,
	}

	clientset := fake.NewSimpleClientset(
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "manager", UID: "00000000-0000-0000-0000-abc123def456"}},
		&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "manager", Name: config.ConfigMapPodTrafficManager}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "work", Name: "web-sync", UID: "clone-uid"}},
	)
	rootClient := recoveryGRPCClient(t, &disconnectGraphRoot{env: env})
	env.svr.GetClient = func(bool) (rpc.DaemonClient, error) { return rootClient, nil }

	hooks := resourceadapter.SyncHooks{
		DeleteRoute: func(ctx context.Context, _ *lifecycle.ResourceRecord) error {
			env.record("leave-sync-route")
			cm, getErr := clientset.CoreV1().ConfigMaps("manager").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if apierrors.IsNotFound(getErr) {
				return nil
			}
			if getErr != nil {
				return getErr
			}
			if cm.Annotations == nil {
				cm.Annotations = map[string]string{}
			}
			delete(cm.Annotations, env.sessionID)
			_, updateErr := clientset.CoreV1().ConfigMaps("manager").Update(ctx, cm, metav1.UpdateOptions{})
			return updateErr
		},
		DeleteClone: func(ctx context.Context, _ *lifecycle.ResourceRecord) error {
			env.record("delete-sync-clone")
			err := clientset.AppsV1().Deployments("work").Delete(ctx, "web-sync", metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		},
		StopWorkers: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			env.record("stop-sync-workers")
			return env.svr.stopSyncWorkers(ctx, record)
		},
	}
	adapters := map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindConnection: ConnectionAdapter{server: env.svr},
		lifecycle.KindDataPlane:  resourceadapter.RootDataPlane{Client: rootClient},
		lifecycle.KindProxyAttachment: resourceadapter.ProxyAttachment{
			Leave: func(context.Context, *lifecycle.ResourceRecord) error {
				env.record("leave-proxy")
				return nil
			},
			ObserveFunc: storedDisconnectObservation,
		},
		lifecycle.KindManagedSOCKS: resourceadapter.ManagedSOCKS{
			Stop: func(_ context.Context, record *lifecycle.ResourceRecord) error {
				connection, _ := env.svr.registry.find(record.Key.ID)
				if control, ok := connection.(*handler.ConnectOptions); ok {
					control.ReplaceSocksStop(nil)
				}
				return nil
			},
			ObserveFunc: storedDisconnectObservation,
		},
		lifecycle.KindSyncSession:    resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:      resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:      resourceadapter.SyncRouteAdapter{Hooks: hooks},
		lifecycle.KindTrafficManager: trafficManagerTestAdapter{env: env},
	}
	for kind, adapter := range adapters {
		adapters[kind] = disconnectGraphAdapter{Adapter: adapter, env: env}
	}
	env.svr.resources = lifecycle.NewManager(store, adapters)

	options := &handler.SyncOptions{Workloads: []string{"deployments/web"}, WorkloadNamespace: "work"}
	control.SetSyncSession(env.sessionID, options)
	runtimeSession := NewSessionLifecycle(nil)
	t.Cleanup(runtimeSession.Teardown)
	env.svr.setSyncRuntime(env.sessionID, &syncRuntime{options: options, controller: control, session: runtimeSession})

	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: "proxy-" + connectionID}
	socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: connectionID}
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: env.sessionID}
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: env.sessionID}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: env.sessionID}
	syncPayloadJSON, err := json.Marshal(lifecyclestore.SyncPayload{
		WorkloadNamespace: "work", ManagerNamespace: "manager", Workloads: []string{"deployments/web"},
		Source: "deployments/web", SourceUID: "source-uid", SessionID: env.sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	syncDomain := lifecycle.DomainRef{Type: "sync", Version: 1, Payload: syncPayloadJSON}
	if err = store.Update(func(state *lifecycle.State) error {
		state.Resources[env.managerKey] = &lifecycle.ResourceRecord{
			Key: env.managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive,
			ObjectRef: lifecycle.ObjectRef{Namespace: "manager", Name: config.ConfigMapPodTrafficManager},
		}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{env.managerKey},
			Phase: lifecycle.PhaseActive, RecoveryPolicy: lifecycle.Recreate,
		}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{
			Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: resourceKeyPointer(connectionKey), Phase: lifecycle.PhaseActive,
		}
		state.Resources[proxyKey] = &lifecycle.ResourceRecord{
			Key: proxyKey, Scope: lifecycle.ScopeCluster, Owner: resourceKeyPointer(connectionKey),
			Requires: []lifecycle.ResourceKey{dataPlaneKey, env.managerKey}, Phase: lifecycle.PhaseActive,
		}
		state.Resources[socksKey] = &lifecycle.ResourceRecord{
			Key: socksKey, Scope: lifecycle.ScopeDaemon, Owner: resourceKeyPointer(connectionKey),
			Requires: []lifecycle.ResourceKey{dataPlaneKey}, Phase: lifecycle.PhaseActive,
		}
		state.Resources[sessionKey] = &lifecycle.ResourceRecord{
			Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: resourceKeyPointer(connectionKey), Phase: lifecycle.PhaseActive, DomainRef: syncDomain,
		}
		state.Resources[cloneKey] = &lifecycle.ResourceRecord{
			Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: resourceKeyPointer(sessionKey), Phase: lifecycle.PhaseActive, DomainRef: syncDomain,
			ObjectRef: lifecycle.ObjectRef{Namespace: "work", Name: "web-sync", UID: "clone-uid", Path: "deployments/web-sync"},
		}
		state.Resources[routeKey] = &lifecycle.ResourceRecord{
			Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: resourceKeyPointer(sessionKey), DomainRef: syncDomain,
			Requires: []lifecycle.ResourceKey{dataPlaneKey, env.managerKey, cloneKey}, Phase: lifecycle.PhaseActive,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *disconnectGraphEnv) addConnectionForPartialDisconnect(connectionID string) lifecycle.ResourceKey {
	e.t.Helper()
	control := &handler.ConnectOptions{
		ConnectionID: connectionID, OwnerID: "owner-" + connectionID,
		ManagerNamespace: "manager", WorkloadNamespace: "work",
	}
	e.svr.registry.add(control, false)
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: "partial-route-" + connectionID}
	if err := e.store.Update(func(state *lifecycle.State) error {
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{
			Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{e.managerKey},
			Phase: lifecycle.PhaseActive, RecoveryPolicy: lifecycle.Recreate,
		}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{
			Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: resourceKeyPointer(connectionKey), Phase: lifecycle.PhaseActive,
		}
		state.Resources[routeKey] = &lifecycle.ResourceRecord{
			Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: resourceKeyPointer(connectionKey),
			Requires: []lifecycle.ResourceKey{dataPlaneKey, e.managerKey}, Phase: lifecycle.PhaseActive,
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return routeKey
}

func persistedConnectionIDs(t *testing.T) []string {
	t.Helper()
	content, err := os.ReadFile(config.GetDBPath())
	if err != nil {
		t.Fatal(err)
	}
	jsonContent, err := yaml.YAMLToJSON(content)
	if err != nil {
		t.Fatal(err)
	}
	var persisted Config
	if err = json.Unmarshal(jsonContent, &persisted); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(persisted.SecondaryConnect))
	for _, record := range persisted.SecondaryConnect {
		ids = append(ids, record.ConnectionID)
	}
	slices.Sort(ids)
	return ids
}

func resourceKeyPointer(key lifecycle.ResourceKey) *lifecycle.ResourceKey { return &key }

func storedDisconnectObservation(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
}

func (e *disconnectGraphEnv) Disconnect(connectionID string) error {
	return e.svr.Disconnect(&disconnectGraphStream{
		ctx: context.Background(),
		req: &rpc.DisconnectRequest{ConnectionID: &connectionID},
	})
}

func (e *disconnectGraphEnv) DisconnectAll() error {
	all := true
	return e.svr.Disconnect(&disconnectGraphStream{
		ctx: context.Background(),
		req: &rpc.DisconnectRequest{All: &all},
	})
}

func (e *disconnectGraphEnv) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *disconnectGraphEnv) Events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func (e *disconnectGraphEnv) AssertEvents(want ...string) {
	e.t.Helper()
	events := e.Events()
	for _, expected := range want {
		if !slices.Contains(events, expected) {
			e.t.Fatalf("events %v do not contain %q", events, expected)
		}
	}
}

func (e *disconnectGraphEnv) AssertBefore(before, after string) {
	e.t.Helper()
	events := e.Events()
	beforeIndex := slices.Index(events, before)
	afterIndex := slices.Index(events, after)
	if beforeIndex < 0 || afterIndex < 0 || beforeIndex >= afterIndex {
		e.t.Fatalf("events %v do not place %q before %q", events, before, after)
	}
}

func (e *disconnectGraphEnv) AssertNotEvent(unexpected string) {
	e.t.Helper()
	if slices.Contains(e.Events(), unexpected) {
		e.t.Fatalf("events %v contain unexpected %q", e.Events(), unexpected)
	}
}

func (e *disconnectGraphEnv) ResourcePhase(kind lifecycle.Kind, id string) lifecycle.Phase {
	record := e.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: kind, ID: id}]
	if record == nil {
		return "Missing"
	}
	return record.Phase
}

func (e *disconnectGraphEnv) ConnectionExists(id string) bool {
	connection, _ := e.svr.registry.find(id)
	return connection != nil
}
