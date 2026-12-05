package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

const (
	fullStoryConnectionA = "conn-a"
	fullStoryConnectionB = "conn-b"
	fullStorySource      = "deployments/web"
)

// TestResourceLifecycleFullStory is the final no-cluster graph recovery story.
// It crosses real user/root gRPC transports and uses the production Manager,
// FileStore, connection/sync adapters, and recovery code. Established-session
// publication, privileged TUN setup, and proxy/sync domain side effects use
// deterministic fake-cluster seams. TestResourceLifecycleProductionConnectAndProxy
// separately covers the production Server.Connect/Server.Proxy admission paths.
func TestResourceLifecycleFullStory(t *testing.T) {
	env := newResourceLifecycleStoryEnv(t)
	ctx := context.Background()

	// Publish two independent connection graphs through the established-session
	// publication seam and real user/root RPC transports.
	for _, id := range []string{fullStoryConnectionA, fullStoryConnectionB} {
		if err := env.connect(ctx, id); err != nil {
			t.Fatalf("connect %s: %v", id, err)
		}
		env.assertPhase(lifecycle.KindConnection, id, lifecycle.PhaseActive)
		env.assertPhase(lifecycle.KindDataPlane, id, lifecycle.PhaseActive)
	}
	if got := env.store.Snapshot().SchemaVersion; got != 2 {
		t.Fatalf("store schema=%d, want v2", got)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(env.storePath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("store permissions=%v err=%v, want 0600", info, err)
		}
	}

	// Proxy admission owns attachment creation. Publish its real cluster marker
	// and verify the graph retains the shared manager as Requires, not Owner.
	env.proxy(fullStoryConnectionA)
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: fullStoryConnectionA}
	proxy := env.store.Snapshot().Resources[proxyKey]
	if proxy == nil || proxy.Owner == nil || proxy.Owner.ID != fullStoryConnectionA || !slices.Contains(proxy.Requires, env.managerKey) {
		t.Fatalf("proxy graph=%+v control=%+v manager=%+v resources=%+v", proxy, env.controls[fullStoryConnectionA], env.managerKey, env.store.Snapshot().Resources)
	}
	if got := env.managerConfigMap().Annotations["proxy-"+fullStoryConnectionA]; got != "owner-"+fullStoryConnectionA {
		t.Fatalf("proxy marker=%q", got)
	}

	// Sync one source on each connection. Both SyncSessions, clones, and routes
	// must coexist in the FileStore and ConfigMap.
	for _, id := range []string{fullStoryConnectionA, fullStoryConnectionB} {
		if err := env.sync(ctx, id); err != nil {
			t.Fatalf("sync %s: %v", id, err)
		}
	}
	sessionA := lifecycle.StableID(fullStoryConnectionA, "work-a", fullStorySource)
	sessionB := lifecycle.StableID(fullStoryConnectionB, "work-b", fullStorySource)
	for connectionID, sessionID := range map[string]string{fullStoryConnectionA: sessionA, fullStoryConnectionB: sessionB} {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			env.assertPhase(kind, sessionID, lifecycle.PhaseActive)
		}
		if env.controls[connectionID].GetSyncSessions()[sessionID] == nil {
			t.Fatalf("connection %s lost sync session %s", connectionID, sessionID)
		}
		if got := env.managerConfigMap().Annotations[sessionID]; got != fullStorySource {
			t.Fatalf("sync route %s=%q", sessionID, got)
		}
	}

	beforeStatus := env.store.Snapshot().StoreRevision
	status, err := env.userClient.Status(ctx, &rpc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.GetList()) != 2 {
		t.Fatalf("status connections=%d, want two", len(status.GetList()))
	}
	for _, entry := range status.GetList() {
		if len(entry.GetSyncList()) != 1 || entry.GetSyncList()[0].GetWorkload() != fullStorySource {
			t.Fatalf("status %s sync list=%+v", entry.GetConnectionID(), entry.GetSyncList())
		}
		if entry.GetStatus() != StatusOk || entry.GetLifecyclePhase() != string(lifecycle.PhaseActive) {
			rootStatus, _ := env.rootClient.Status(ctx, &rpc.StatusRequest{})
			t.Fatalf("status %s=%s/%s root=%+v registry=%v", entry.GetConnectionID(), entry.GetStatus(), entry.GetLifecyclePhase(), rootStatus, env.root.registryList())
		}
	}
	if got := env.store.Snapshot().StoreRevision; got != beforeStatus {
		t.Fatalf("status wrote store revision %d -> %d", beforeStatus, got)
	}

	// Select A explicitly, then remove only A's sync graph.
	if err = env.use(ctx, fullStoryConnectionA); err != nil {
		t.Fatal(err)
	}
	if err = env.unsync(ctx, fullStorySource); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindSyncSession, sessionA, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncSession, sessionB, lifecycle.PhaseActive)
	if _, err = env.clientset.AppsV1().Deployments("work-a").Get(ctx, "web-sync-a", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("clone A still exists: %v", err)
	}
	if _, err = env.clientset.AppsV1().Deployments("work-b").Get(ctx, "web-sync-b", metav1.GetOptions{}); err != nil {
		t.Fatalf("unsync A removed clone B: %v", err)
	}
	if _, exists := env.managerConfigMap().Annotations[sessionA]; exists {
		t.Fatal("unsync A retained its route")
	}
	if _, exists := env.managerConfigMap().Annotations[sessionB]; !exists {
		t.Fatal("unsync A removed route B")
	}

	// Restart only the user process. The real Store recovery path replays both
	// connections, restores sync deletion ownership without Syncthing, preserves
	// CurrentConnectionID, and observes B as Active/Unhealthy.
	env.restartUser(ctx)
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("current after user restart=%q, want A", got)
	}
	for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
		record := env.resourceRecord(kind, sessionB)
		if record == nil || record.Phase != lifecycle.PhaseActive || record.Health != lifecycle.HealthUnhealthy {
			t.Fatalf("recovered %s=%+v, want Active/Unhealthy", kind, record)
		}
	}
	if env.svr.getSyncRuntime(sessionB) == nil || env.controls[fullStoryConnectionB].GetSyncSessions()[sessionB] == nil {
		t.Fatal("user restart lost B's sync cleanup ownership")
	}

	// A route is removed before its clone. Clone failure retains the session and
	// control retry handles while independent data-plane cleanup can finish.
	cloneErr := errors.New("injected clone delete failure")
	env.cloneFailures[sessionB] = 1
	err = env.disconnect(ctx, fullStoryConnectionB)
	if err == nil || !strings.Contains(err.Error(), cloneErr.Error()) {
		t.Fatalf("disconnect B error=%v, want injected cause", err)
	}
	if got := exitcode.FromError(err); got != exitcode.CleanupFailed {
		t.Fatalf("disconnect B exit code=%d, want %d: %v", got, exitcode.CleanupFailed, err)
	}
	env.assertPhase(lifecycle.KindSyncRoute, sessionB, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncClone, sessionB, lifecycle.PhaseCleanupPending)
	// The session is the failed clone's owner and stays Active so its worker
	// runtime remains available to the retry; the graph root is CleanupPending.
	env.assertPhase(lifecycle.KindSyncSession, sessionB, lifecycle.PhaseActive)
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionB, lifecycle.PhaseCleanupPending)
	env.assertPhase(lifecycle.KindDataPlane, fullStoryConnectionB, lifecycle.PhaseRemoved)
	if env.svr.getSyncRuntime(sessionB) == nil || env.controls[fullStoryConnectionB] == nil {
		t.Fatal("failed disconnect discarded B retry state")
	}
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("failed disconnect changed current=%q", got)
	}
	env.assertEventOrder("delete-route:"+sessionB, "delete-clone:"+sessionB)
	env.assertEventOrder("delete-route:"+sessionB, "disconnect-data-plane:"+fullStoryConnectionB)

	// Retrying the same disconnect finishes B exactly once, leaves A selected,
	// and does not delete the shared TrafficManager.
	if err = env.disconnect(ctx, fullStoryConnectionB); err != nil {
		t.Fatalf("retry disconnect B: %v", err)
	}
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionB, lifecycle.PhaseRemoved)
	if env.connectionExists(fullStoryConnectionB) || env.svr.getSyncRuntime(sessionB) != nil {
		t.Fatal("successful retry retained B runtime state")
	}
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("current after retry=%q, want A", got)
	}
	env.assertPhase(lifecycle.KindTrafficManager, env.managerKey.ID, lifecycle.PhaseActive)
	if _, err = env.clientset.AppsV1().Deployments("default").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{}); err != nil {
		t.Fatalf("ordinary disconnect deleted shared manager: %v", err)
	}

	// Quit cleans A (including its proxy marker), leaves user-owned source
	// workloads and shared manager resources untouched, and retains readable logs.
	if err = env.quit(ctx); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionA, lifecycle.PhaseRemoved)
	if env.quitCalls.Load() != 1 || len(env.root.registryList()) != 0 {
		t.Fatalf("quit calls=%d root sessions=%v", env.quitCalls.Load(), env.root.registryList())
	}
	if _, exists := env.managerConfigMap().Annotations["proxy-"+fullStoryConnectionA]; exists {
		t.Fatal("quit retained A proxy marker")
	}
	for _, namespace := range []string{"work-a", "work-b"} {
		if _, err = env.clientset.AppsV1().Deployments(namespace).Get(ctx, "web", metav1.GetOptions{}); err != nil {
			t.Fatalf("quit deleted pre-existing source %s/web: %v", namespace, err)
		}
	}
	env.assertPhase(lifecycle.KindTrafficManager, env.managerKey.ID, lifecycle.PhaseActive)
	for key, record := range env.store.Snapshot().Resources {
		if (key.Kind == lifecycle.KindSyncClone || key.Kind == lifecycle.KindSyncRoute) && record.Phase != lifecycle.PhaseRemoved {
			t.Fatalf("orphan lifecycle resource %s=%s", key.String(), record.Phase)
		}
	}
	if got := exitcode.FromError(env.logs(ctx)); got != exitcode.Success {
		t.Fatalf("logs exit code=%d", got)
	}
	if output := env.logOutput.String(); !strings.Contains(output, "[USER] lifecycle-story-user") || !strings.Contains(output, "[ROOT] lifecycle-story-root") {
		t.Fatalf("logs output=%q", output)
	}
	if _, err := os.Stat(os.Getenv("KUBECONFIG")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ambient kubeconfig sentinel changed or was materialized: %v", err)
	}
}

type resourceLifecycleStoryEnv struct {
	t          *testing.T
	storePath  string
	store      *lifecyclestore.FileStore
	clientset  *fake.Clientset
	managerKey lifecycle.ResourceKey
	userLog    *lumberjack.Logger
	rootLog    *lumberjack.Logger
	root       *Server
	rootClient rpc.DaemonClient
	rootRPC    *resourceLifecycleRPC

	mu         sync.Mutex
	svr        *Server
	user       *resourceLifecycleUser
	userRPC    *resourceLifecycleRPC
	userClient rpc.DaemonClient
	controls   map[string]*handler.ConnectOptions
	events     []string

	cloneFailures map[string]int
	quitCalls     atomic.Int32
	logOutput     strings.Builder
}

type resourceLifecycleUser struct {
	rpc.UnimplementedDaemonServer
	env *resourceLifecycleStoryEnv
}

func (u *resourceLifecycleUser) Connect(stream rpc.Daemon_ConnectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	var id string
	if isConnectionRestore(stream.Context()) {
		id, err = u.env.restoreControl(req)
	} else {
		id, err = u.env.ensureControl(req)
	}
	if err != nil {
		return err
	}
	return stream.Send(&rpc.ConnectResponse{ConnectionID: id})
}

func (u *resourceLifecycleUser) Sync(stream rpc.Daemon_SyncServer) error {
	return u.env.svr.Sync(stream)
}
func (u *resourceLifecycleUser) Unsync(stream rpc.Daemon_UnsyncServer) error {
	return u.env.svr.Unsync(stream)
}
func (u *resourceLifecycleUser) Status(ctx context.Context, req *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	return u.env.svr.Status(ctx, req)
}
func (u *resourceLifecycleUser) Disconnect(stream rpc.Daemon_DisconnectServer) error {
	return u.env.svr.Disconnect(stream)
}
func (u *resourceLifecycleUser) ConnectionUse(ctx context.Context, req *rpc.ConnectionUseRequest) (*rpc.ConnectionUseResponse, error) {
	return u.env.svr.ConnectionUse(ctx, req)
}
func (u *resourceLifecycleUser) Quit(stream rpc.Daemon_QuitServer) error {
	return u.env.svr.Quit(stream)
}
func (u *resourceLifecycleUser) Logs(stream rpc.Daemon_LogsServer) error {
	return u.env.svr.Logs(stream)
}

type resourceLifecycleRPC struct {
	listener *bufconn.Listener
	server   *grpc.Server
	conn     *grpc.ClientConn
	once     sync.Once
}

func startResourceLifecycleRPC(t *testing.T, impl rpc.DaemonServer) (*resourceLifecycleRPC, rpc.DaemonClient) {
	t.Helper()
	transport := &resourceLifecycleRPC{listener: bufconn.Listen(1024 * 1024)}
	transport.server = grpc.NewServer(
		grpc.ChainUnaryInterceptor(rpc.UnaryPanicHandler, rpc.UnaryClassifyInterceptor),
		grpc.ChainStreamInterceptor(rpc.StreamPanicHandler, rpc.StreamClassifyInterceptor),
	)
	rpc.RegisterDaemonServer(transport.server, impl)
	go func() { _ = transport.server.Serve(transport.listener) }()
	conn, err := grpc.NewClient("passthrough:///resource-lifecycle",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return transport.listener.Dial() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	transport.conn = conn
	t.Cleanup(transport.Close)
	return transport, rpc.NewDaemonClient(conn)
}

func (r *resourceLifecycleRPC) Close() {
	r.once.Do(func() {
		if r.conn != nil {
			_ = r.conn.Close()
		}
		if r.server != nil {
			r.server.Stop()
		}
		if r.listener != nil {
			_ = r.listener.Close()
		}
	})
}

type resourceLifecycleRoot struct {
	*Server
}

func (r *resourceLifecycleRoot) Status(ctx context.Context, req *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	response, err := r.Server.Status(ctx, req)
	if err != nil {
		return nil, err
	}
	// The data-session seam deliberately creates no host TUN. Preserve the real
	// registry/status path and substitute only the physical-device verdict.
	for _, entry := range response.GetList() {
		entry.Status = StatusOk
	}
	return response, nil
}

type resourceLifecycleDataSession struct {
	*handler.DataSession
	env       *resourceLifecycleStoryEnv
	ctx       context.Context
	heartbeat time.Time
}

func (s *resourceLifecycleDataSession) DoConnect(ctx context.Context) error {
	s.ctx = ctx
	s.heartbeat = time.Now()
	s.env.record("connect-root:" + s.ConnectionID)
	return nil
}
func (s *resourceLifecycleDataSession) Context() context.Context        { return s.ctx }
func (s *resourceLifecycleDataSession) GetLastHeartbeat() time.Time     { return s.heartbeat }
func (s *resourceLifecycleDataSession) GetLocalTunIP() (string, string) { return "198.18.0.2", "" }
func (s *resourceLifecycleDataSession) StatusSnapshot(context.Context) (handler.SessionStatus, error) {
	return handler.SessionStatus{}, nil
}
func (s *resourceLifecycleDataSession) Cleanup(ctx context.Context) error {
	s.env.record("disconnect-data-plane:" + s.ConnectionID)
	return s.DataSession.Cleanup(ctx)
}

func newResourceLifecycleStoryEnv(t *testing.T) *resourceLifecycleStoryEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "ambient-kubeconfig-must-not-be-read"))
	storePath := filepath.Join(home, "state", "resources.yaml")
	store, err := lifecyclestore.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	clientset := fake.NewSimpleClientset(
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("00000000-0000-0000-0000-abc123def456")}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: config.ConfigMapPodTrafficManager, UID: types.UID("shared-manager")}},
		&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: config.ConfigMapPodTrafficManager, UID: types.UID("shared-manager-config")}, Data: map[string]string{config.KeyEnvoy: ""}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "work-a", Name: "web", UID: types.UID("source-a")}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "work-b", Name: "web", UID: types.UID("source-b")}},
	)
	resourceLifecycleKubeconfig = fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: resource-lifecycle
  cluster:
    server: %s
contexts:
- name: resource-lifecycle
  context:
    cluster: resource-lifecycle
    namespace: work-a
current-context: resource-lifecycle
users:
- name: resource-lifecycle
  user:
    token: no-cluster-token
`, startResourceLifecycleAPI(t, clientset))
	env := &resourceLifecycleStoryEnv{
		t: t, storePath: storePath, store: store, clientset: clientset,
		managerKey: lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "default" + "/" + config.ConfigMapPodTrafficManager},
		userLog:    &lumberjack.Logger{Filename: config.GetDaemonLogPath(false)}, rootLog: &lumberjack.Logger{Filename: config.GetDaemonLogPath(true)},
		controls: map[string]*handler.ConnectOptions{}, cloneFailures: map[string]int{},
	}
	t.Cleanup(func() { _ = env.userLog.Close(); _ = env.rootLog.Close() })
	root := &Server{IsSudo: true, LogFile: env.rootLog}
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		return &resourceLifecycleDataSession{DataSession: ds, env: env}
	}
	env.root = root
	env.rootRPC, env.rootClient = startResourceLifecycleRPC(t, &resourceLifecycleRoot{Server: root})
	env.svr = env.newUserServer(store)
	env.startUser()
	return env
}

func (e *resourceLifecycleStoryEnv) newUserServer(store lifecycle.Store) *Server {
	svr := &Server{LogFile: e.userLog, resourceStore: store}
	svr.GetClient = func(isSudo bool) (rpc.DaemonClient, error) {
		if isSudo {
			return e.rootClient, nil
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.userClient == nil {
			return nil, errors.New("user RPC is stopped")
		}
		return e.userClient, nil
	}
	svr.SetCancel(func() { e.quitCalls.Add(1) })
	svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, namespace, source string) (string, string, error) {
		return source, "uid-" + namespace + "-" + source, nil
	}
	svr.resources = lifecycle.NewManager(store, e.realAdapters(svr))
	return svr
}

func (e *resourceLifecycleStoryEnv) realAdapters(svr *Server) map[lifecycle.Kind]lifecycle.Adapter {
	hooks := resourceadapter.SyncHooks{
		EnsureClone: func(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			payload := resourceLifecycleSyncPayload(record)
			e.record("ensure-clone:" + payload.SessionID)
			name := "web-sync-a"
			if payload.WorkloadNamespace == "work-b" {
				name = "web-sync-b"
			}
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Namespace: payload.WorkloadNamespace, Name: name, UID: types.UID("clone-" + payload.SessionID),
				Labels: map[string]string{config.ManageBy: config.ConfigMapPodTrafficManager, "owner-ref": name, "origin-workload": "web"},
			}}
			created, err := e.clientset.AppsV1().Deployments(payload.WorkloadNamespace).Create(ctx, deployment, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				created, err = e.clientset.AppsV1().Deployments(payload.WorkloadNamespace).Get(ctx, name, metav1.GetOptions{})
			}
			if err != nil {
				return lifecycle.Observation{}, err
			}
			return lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: payload.WorkloadNamespace, Name: name, UID: string(created.UID), Path: "deployments/" + name}, Health: lifecycle.HealthHealthy}, nil
		},
		EnsureRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			e.record("ensure-route:" + payload.SessionID)
			return e.updateManagerConfigMap(ctx, func(cm *v1.ConfigMap) {
				cm.Annotations[payload.SessionID] = payload.Source
			})
		},
		DeleteRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			e.record("delete-route:" + payload.SessionID)
			return e.updateManagerConfigMap(ctx, func(cm *v1.ConfigMap) { delete(cm.Annotations, payload.SessionID) })
		},
		DeleteClone: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			e.record("delete-clone:" + payload.SessionID)
			if e.cloneFailures[payload.SessionID] > 0 {
				e.cloneFailures[payload.SessionID]--
				return errors.New("injected clone delete failure")
			}
			err := e.clientset.AppsV1().Deployments(record.ObjectRef.Namespace).Delete(ctx, record.ObjectRef.Name, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		},
		StopWorkers: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			e.record("stop-workers:" + record.Key.ID)
			return svr.stopSyncWorkers(ctx, record)
		},
		Observe: func(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			observation := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: lifecycle.HealthHealthy, Revision: record.Revision}
			if record.Key.Kind != lifecycle.KindSyncClone || record.ObjectRef.IsZero() {
				return observation, nil
			}
			clone, err := e.clientset.AppsV1().Deployments(record.ObjectRef.Namespace).Get(ctx, record.ObjectRef.Name, metav1.GetOptions{})
			if err != nil {
				return observation, err
			}
			observation.ObjectRef.UID = string(clone.UID)
			return observation, nil
		},
	}
	return map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindConnection: ConnectionAdapter{server: svr, publish: func(ctx context.Context, operation *controlSessionOperation) error {
			control := operation.connect
			stream, err := e.rootClient.Connect(ctx)
			if err != nil {
				return err
			}
			req := &rpc.ConnectRequest{ConnectionID: control.ConnectionID, OwnerID: control.OwnerID, Namespace: control.WorkloadNamespace, ManagerNamespace: control.ManagerNamespace, KubeconfigBytes: resourceLifecycleKubeconfig}
			if err = stream.Send(req); err != nil {
				return err
			}
			_ = stream.CloseSend()
			for {
				_, err = stream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
			}
			svr.registry.add(control, false)
			e.record("connect:" + control.ConnectionID)
			return nil
		}},
		lifecycle.KindDataPlane: resourceadapter.RootDataPlane{Client: e.rootClient},
		lifecycle.KindProxyAttachment: resourceadapter.ProxyAttachment{
			Leave: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
				e.record("leave-proxy:" + record.Key.ID)
				return e.updateManagerConfigMap(ctx, func(cm *v1.ConfigMap) { delete(cm.Annotations, "proxy-"+record.Key.ID) })
			},
			ObserveFunc: storedDisconnectObservation,
		},
		lifecycle.KindManagedSOCKS: resourceadapter.ManagedSOCKS{Stop: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			if connection, _ := svr.registry.find(record.Key.ID); connection != nil {
				connection.(*handler.ConnectOptions).ReplaceSocksStop(nil)
			}
			return nil
		}, ObserveFunc: storedDisconnectObservation},
		lifecycle.KindSyncSession:    resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:      resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:      resourceadapter.SyncRouteAdapter{Hooks: hooks},
		lifecycle.KindTrafficManager: resourceadapter.TrafficManagerAdapter{Clientset: e.clientset},
	}
}

func resourceLifecycleSyncPayload(record *lifecycle.ResourceRecord) lifecyclestore.SyncPayload {
	var payload lifecyclestore.SyncPayload
	_ = json.Unmarshal(record.DomainRef.Payload, &payload)
	return payload
}

func (e *resourceLifecycleStoryEnv) startUser() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.user = &resourceLifecycleUser{env: e}
	e.userRPC, e.userClient = startResourceLifecycleRPC(e.t, e.user)
}

func (e *resourceLifecycleStoryEnv) ensureControl(req *rpc.ConnectRequest) (string, error) {
	id := map[string]string{"work-a": fullStoryConnectionA, "work-b": fullStoryConnectionB}[req.Namespace]
	if id == "" {
		id = req.ConnectionID
	}
	e.mu.Lock()
	svr := e.svr
	existing := e.controls[id]
	e.mu.Unlock()
	if existing != nil {
		return id, svr.selectConnection(existing)
	}
	control := &handler.ConnectOptions{
		ConnectionID: id, OwnerID: "owner-" + id, ManagerNamespace: "default", WorkloadNamespace: req.Namespace,
		OriginKubeconfigPath: "inline://resource-lifecycle",
	}
	req = proto.Clone(req).(*rpc.ConnectRequest)
	req.ConnectionID, req.OwnerID, req.ManagerNamespace, req.KubeconfigBytes = id, control.OwnerID, "default", resourceLifecycleKubeconfig
	raw, err := proto.Marshal(req)
	if err != nil {
		return "", err
	}
	control.RequestRaw = raw
	if err = control.InitClient(util.InitFactoryByBytes([]byte(resourceLifecycleKubeconfig), req.Namespace)); err != nil {
		return "", err
	}
	control.ManagerNamespace = "default"
	if err = control.EnsureConfigMapSynced(context.Background()); err != nil {
		return "", err
	}
	control.AddRollbackFunc(func() error { e.record("cleanup-control:" + id); return nil })
	record, err := svr.prepareConnectionResource(control)
	if err != nil {
		return "", err
	}
	operation := &controlSessionOperation{connect: control}
	if _, err = svr.resources.Ensure(withControlSessionOperation(context.Background(), operation), record); err != nil {
		return "", err
	}
	e.mu.Lock()
	e.controls[id] = control
	e.mu.Unlock()
	return id, svr.selectConnection(control)
}

func (e *resourceLifecycleStoryEnv) restoreControl(req *rpc.ConnectRequest) (string, error) {
	e.mu.Lock()
	svr := e.svr
	e.mu.Unlock()
	control := &handler.ConnectOptions{
		ConnectionID: req.ConnectionID, OwnerID: req.OwnerID, ManagerNamespace: req.ManagerNamespace,
		WorkloadNamespace: req.Namespace, OriginKubeconfigPath: "inline://resource-lifecycle",
	}
	raw, err := proto.Marshal(req)
	if err != nil {
		return "", err
	}
	control.RequestRaw = raw
	if err = control.InitClient(util.InitFactoryByBytes([]byte(req.KubeconfigBytes), req.Namespace)); err != nil {
		return "", err
	}
	control.ManagerNamespace = req.ManagerNamespace
	if err = control.EnsureConfigMapSynced(context.Background()); err != nil {
		return "", err
	}
	control.AddRollbackFunc(func() error { e.record("cleanup-control:" + req.ConnectionID); return nil })
	svr.registry.add(control, false)
	e.mu.Lock()
	e.controls[req.ConnectionID] = control
	e.mu.Unlock()
	e.record("restore-control:" + req.ConnectionID)
	return req.ConnectionID, nil
}

func (e *resourceLifecycleStoryEnv) restartUser(ctx context.Context) {
	e.mu.Lock()
	old := e.svr
	if old != nil {
		old.syncRuntimeMu.Lock()
		for _, runtime := range old.syncRuntimes {
			if runtime != nil && runtime.session != nil {
				runtime.session.Teardown()
			}
		}
		old.syncRuntimeMu.Unlock()
	}
	if e.userRPC != nil {
		e.userRPC.Close()
	}
	e.userClient = nil
	e.mu.Unlock()
	store, err := lifecyclestore.Open(e.storePath)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
	e.mu.Lock()
	e.svr = e.newUserServer(store)
	e.mu.Unlock()
	e.startUser()
	e.svr.RestoreAndReconcile(ctx)
}

func (e *resourceLifecycleStoryEnv) connect(ctx context.Context, id string) error {
	namespace := "work-a"
	if id == fullStoryConnectionB {
		namespace = "work-b"
	}
	stream, err := e.userClient.Connect(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.ConnectRequest{Namespace: namespace, KubeconfigBytes: resourceLifecycleKubeconfig}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	var responseID string
	for {
		response, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return recvErr
		}
		if response.ConnectionID != "" {
			responseID = response.ConnectionID
		}
	}
	if responseID != id {
		return fmt.Errorf("connect response ID=%q, want %q", responseID, id)
	}
	return nil
}

func (e *resourceLifecycleStoryEnv) sync(ctx context.Context, id string) error {
	namespace := "work-a"
	if id == fullStoryConnectionB {
		namespace = "work-b"
	}
	stream, err := e.userClient.Sync(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.SyncRequest{Namespace: namespace, Workloads: []string{fullStorySource}, KubeconfigBytes: resourceLifecycleKubeconfig, LocalDir: "/local", RemoteDir: "/remote"}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *resourceLifecycleStoryEnv) use(ctx context.Context, id string) error {
	_, err := e.userClient.ConnectionUse(ctx, &rpc.ConnectionUseRequest{ConnectionID: id})
	return err
}

func (e *resourceLifecycleStoryEnv) unsync(ctx context.Context, workload string) error {
	stream, err := e.userClient.Unsync(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.UnsyncRequest{Workloads: []string{workload}}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *resourceLifecycleStoryEnv) disconnect(ctx context.Context, id string) error {
	stream, err := e.userClient.Disconnect(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.DisconnectRequest{ConnectionID: &id}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *resourceLifecycleStoryEnv) quit(ctx context.Context) error {
	stream, err := e.userClient.Quit(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.QuitRequest{}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *resourceLifecycleStoryEnv) logs(ctx context.Context) error {
	_, _ = fmt.Fprintln(e.userLog, "lifecycle-story-user")
	_, _ = fmt.Fprintln(e.rootLog, "lifecycle-story-root")
	stream, err := e.userClient.Logs(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.LogRequest{Lines: 10000}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		response, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return nil
		}
		if recvErr != nil {
			return recvErr
		}
		e.logOutput.WriteString(response.GetMessage())
	}
}

func (e *resourceLifecycleStoryEnv) proxy(id string) {
	e.record("proxy:" + id)
	if err := e.updateManagerConfigMap(context.Background(), func(cm *v1.ConfigMap) { cm.Annotations["proxy-"+id] = "owner-" + id }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *resourceLifecycleStoryEnv) updateManagerConfigMap(ctx context.Context, update func(*v1.ConfigMap)) error {
	cm, err := e.clientset.CoreV1().ConfigMaps("default").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	update(cm)
	_, err = e.clientset.CoreV1().ConfigMaps("default").Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

func (e *resourceLifecycleStoryEnv) managerConfigMap() *v1.ConfigMap {
	cm, err := e.clientset.CoreV1().ConfigMaps("default").Get(context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return cm
}

func (e *resourceLifecycleStoryEnv) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *resourceLifecycleStoryEnv) assertEventOrder(expected ...string) {
	e.t.Helper()
	e.mu.Lock()
	events := slices.Clone(e.events)
	e.mu.Unlock()
	position := 0
	for _, event := range events {
		if position < len(expected) && event == expected[position] {
			position++
		}
	}
	if position != len(expected) {
		e.t.Fatalf("events %v do not contain ordered sequence %v", events, expected)
	}
}

func (e *resourceLifecycleStoryEnv) resourceRecord(kind lifecycle.Kind, id string) *lifecycle.ResourceRecord {
	return e.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: kind, ID: id}]
}

func (e *resourceLifecycleStoryEnv) assertPhase(kind lifecycle.Kind, id string, phase lifecycle.Phase) {
	e.t.Helper()
	if record := e.resourceRecord(kind, id); record == nil || record.Phase != phase {
		e.t.Fatalf("%s/%s phase=%+v, want %s", kind, id, record, phase)
	}
}

func (e *resourceLifecycleStoryEnv) current() string {
	e.mu.Lock()
	svr := e.svr
	e.mu.Unlock()
	_, current := svr.registry.snapshot()
	return current
}

func (e *resourceLifecycleStoryEnv) connectionExists(id string) bool {
	connection, _ := e.svr.registry.find(id)
	return connection != nil
}

func (s *Server) registryList() []string {
	connections, _ := s.registry.snapshot()
	ids := make([]string, 0, len(connections))
	for _, connection := range connections {
		ids = append(ids, connection.GetConnectionID())
	}
	return ids
}

var resourceLifecycleKubeconfig string

func startResourceLifecycleAPI(t *testing.T, clientset *fake.Clientset) string {
	t.Helper()
	const collection = "/api/v1/namespaces/default/configmaps"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case collection:
			cm, err := clientset.CoreV1().ConfigMaps("default").Get(r.Context(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			if r.URL.Query().Get("watch") == "true" {
				// No watch events are needed: production Refresh performs a direct GET
				// and updates the same informer store after each test-side write.
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(&v1.ConfigMapList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []v1.ConfigMap{*cm}})
		case collection + "/" + config.ConfigMapPodTrafficManager:
			cm, err := clientset.CoreV1().ConfigMaps("default").Get(r.Context(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(cm)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}
