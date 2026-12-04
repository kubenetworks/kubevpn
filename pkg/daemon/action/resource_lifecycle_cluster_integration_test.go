//go:build integration

package action

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

const documentedClusterContext = "kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027"

// TestResourceLifecycleClusterAcceptance exercises the lifecycle graph against
// a real API server without modifying pre-existing namespaces or workloads.
// Privileged host networking is replaced at DataSession.DoConnect; Kubernetes
// objects, FileStore, Manager, recovery, SyncAdapters and root RPCs are real.
func TestResourceLifecycleClusterAcceptance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	clientset, kubeconfig := clusterAcceptanceClient(t, ctx)
	env := newClusterLifecycleEnv(t, clientset, kubeconfig)

	for _, id := range []string{fullStoryConnectionA, fullStoryConnectionB} {
		if err := env.connect(id); err != nil {
			t.Fatalf("connect %s: %v", id, err)
		}
		env.assertPhase(lifecycle.KindConnection, id, lifecycle.PhaseActive)
	}
	if err := env.sync(fullStoryConnectionA); err != nil {
		t.Fatal(err)
	}
	if err := env.sync(fullStoryConnectionB); err != nil {
		t.Fatal(err)
	}
	sessionA := lifecycle.StableID(fullStoryConnectionA, fullStorySource)
	sessionB := lifecycle.StableID(fullStoryConnectionB, fullStorySource)
	for _, id := range []string{sessionA, sessionB} {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			env.assertPhase(kind, id, lifecycle.PhaseActive)
		}
	}

	// Partial unsync must delete only A's real clone and route marker.
	if err := env.use(fullStoryConnectionA); err != nil {
		t.Fatal(err)
	}
	if err := env.svr.Unsync(&actionUnsyncServer{ctx: ctx, req: &rpc.UnsyncRequest{Workloads: []string{fullStorySource}}}); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindSyncSession, sessionA, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncSession, sessionB, lifecycle.PhaseActive)
	env.assertCloneAbsent("work-a", "web-sync-a")
	env.assertClonePresent("work-b", "web-sync-b")
	if _, exists := env.managerConfigMap(ctx).Annotations[sessionA]; exists {
		t.Fatal("partial unsync retained route A")
	}
	if _, exists := env.managerConfigMap(ctx).Annotations[sessionB]; !exists {
		t.Fatal("partial unsync deleted route B")
	}

	// Simulate a root crash, then restart the user process. Store replay must
	// recreate both root references and recover B without starting Syncthing.
	env.restartRoot()
	env.restartUser(ctx)
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("current after user/root restart=%q, want A", got)
	}
	for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
		record := env.record(kind, sessionB)
		if record == nil || record.Phase != lifecycle.PhaseActive || record.Health != lifecycle.HealthUnhealthy {
			t.Fatalf("recovered %s=%+v, want Active/Unhealthy", kind, record)
		}
	}
	if got := env.root.registryList(); len(got) != 2 {
		t.Fatalf("root sessions after restart=%v, want A and B", got)
	}

	cloneErr := errors.New("injected cluster clone delete failure")
	env.cloneFailures[sessionB] = 1
	err := env.svr.Disconnect(&disconnectGraphStream{ctx: ctx, req: &rpc.DisconnectRequest{ConnectionID: ptr.To(fullStoryConnectionB)}})
	if err == nil || !strings.Contains(err.Error(), cloneErr.Error()) {
		t.Fatalf("disconnect B error=%v", err)
	}
	if got := exitcode.FromError(exitcode.AsStatusError(err)); got != exitcode.CleanupFailed {
		t.Fatalf("disconnect B exit code=%d, want %d", got, exitcode.CleanupFailed)
	}
	env.assertPhase(lifecycle.KindSyncRoute, sessionB, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncClone, sessionB, lifecycle.PhaseCleanupPending)
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionB, lifecycle.PhaseCleanupPending)
	env.assertClonePresent("work-b", "web-sync-b")
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("failed cleanup changed current=%q", got)
	}

	// Retry is idempotent and does not disturb A or the shared manager.
	if err = env.svr.Disconnect(&disconnectGraphStream{ctx: ctx, req: &rpc.DisconnectRequest{ConnectionID: ptr.To(fullStoryConnectionB)}}); err != nil {
		t.Fatal(err)
	}
	env.assertCloneAbsent("work-b", "web-sync-b")
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionB, lifecycle.PhaseRemoved)
	if got := env.current(); got != fullStoryConnectionA {
		t.Fatalf("current after retry=%q, want A", got)
	}
	env.assertPhase(lifecycle.KindTrafficManager, env.managerKey.ID, lifecycle.PhaseActive)
	env.assertManagerPresent(ctx)

	if err = env.svr.Disconnect(&disconnectGraphStream{ctx: ctx, req: &rpc.DisconnectRequest{ConnectionID: ptr.To(fullStoryConnectionA)}}); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindConnection, fullStoryConnectionA, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindTrafficManager, env.managerKey.ID, lifecycle.PhaseActive)
	env.assertManagerPresent(ctx)
	if got := env.root.registryList(); len(got) != 0 {
		t.Fatalf("root sessions after disconnect=%v", got)
	}
	for _, namespace := range []string{"work-a", "work-b"} {
		if _, err = env.clientset.AppsV1().Deployments(env.namespaces[namespace]).Get(ctx, "web", metav1.GetOptions{}); err != nil {
			t.Fatalf("disconnect deleted source %s/web: %v", namespace, err)
		}
	}
	env.assertNoOrphans(ctx)

	// Only the explicit shared-manager deletion may remove the manager. The
	// adapter targets this test's unique namespace, never central/shared RBAC.
	if err = env.svr.resources.Delete(ctx, env.managerKey); err != nil {
		t.Fatalf("explicit manager uninstall: %v", err)
	}
	env.assertPhase(lifecycle.KindTrafficManager, env.managerKey.ID, lifecycle.PhaseRemoved)
	_, err = env.clientset.AppsV1().Deployments(env.managerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("manager still exists after explicit uninstall: %v", err)
	}
}

func clusterAcceptanceClient(t *testing.T, ctx context.Context) (kubernetes.Interface, []byte) {
	t.Helper()
	path := os.Getenv("KUBEVPN_TEST_KUBECONFIG")
	if path == "" {
		path = "/data/.kube/config"
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("real-cluster acceptance unavailable: read explicit kubeconfig %s: %v", path, err)
	}
	overrides := &clientcmd.ConfigOverrides{}
	if path == "/data/.kube/config" {
		// Never use the documented file's unreachable orbstack default.
		overrides.CurrentContext = documentedClusterContext
	}
	if contextName := os.Getenv("KUBEVPN_TEST_CONTEXT"); contextName != "" {
		overrides.CurrentContext = contextName
	}
	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path}, overrides,
	)
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		t.Fatalf("load explicit acceptance kubeconfig: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = clientset.Discovery().ServerVersion(); err != nil {
		t.Fatalf("acceptance API server %s is unavailable: %v", restConfig.Host, err)
	}
	return clientset, content
}

type clusterLifecycleEnv struct {
	t                *testing.T
	clientset        kubernetes.Interface
	kubeconfig       string
	storePath        string
	store            *lifecyclestore.FileStore
	managerNamespace string
	managerKey       lifecycle.ResourceKey
	namespaces       map[string]string
	logFile          *lumberjack.Logger
	svr              *Server
	root             *Server
	rootRPC          *resourceLifecycleRPC
	rootClient       rpc.DaemonClient
	userRPC          *resourceLifecycleRPC
	userClient       rpc.DaemonClient
	controls         map[string]*handler.ConnectOptions
	cloneFailures    map[string]int
}

type clusterLifecycleUser struct {
	rpc.UnimplementedDaemonServer
	env *clusterLifecycleEnv
}

func (u *clusterLifecycleUser) Connect(stream rpc.Daemon_ConnectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if !isConnectionRestore(stream.Context()) {
		return errors.New("cluster acceptance user transport only accepts recovery")
	}
	if err = u.env.restoreControl(req); err != nil {
		return err
	}
	return stream.Send(&rpc.ConnectResponse{ConnectionID: req.ConnectionID})
}

type clusterLifecycleDataSession struct {
	*handler.DataSession
	ctx       context.Context
	heartbeat time.Time
}

func (s *clusterLifecycleDataSession) DoConnect(ctx context.Context) error {
	s.ctx, s.heartbeat = ctx, time.Now()
	return nil
}
func (s *clusterLifecycleDataSession) Context() context.Context        { return s.ctx }
func (s *clusterLifecycleDataSession) GetLastHeartbeat() time.Time     { return s.heartbeat }
func (s *clusterLifecycleDataSession) GetLocalTunIP() (string, string) { return "198.18.0.2", "" }
func (s *clusterLifecycleDataSession) StatusSnapshot(context.Context) (handler.SessionStatus, error) {
	return handler.SessionStatus{}, nil
}

func newClusterLifecycleEnv(t *testing.T, clientset kubernetes.Interface, kubeconfig []byte) *clusterLifecycleEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "ambient-must-not-be-used"))
	prefix := "kubevpn-lc-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	env := &clusterLifecycleEnv{
		t: t, clientset: clientset, kubeconfig: string(kubeconfig), storePath: filepath.Join(home, "resources.yaml"),
		managerNamespace: prefix + "-manager", namespaces: map[string]string{"work-a": prefix + "-work-a", "work-b": prefix + "-work-b"},
		logFile: &lumberjack.Logger{Filename: filepath.Join(home, "user.log")}, controls: map[string]*handler.ConnectOptions{}, cloneFailures: map[string]int{},
	}
	env.managerKey = lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: env.managerNamespace + "/" + config.ConfigMapPodTrafficManager}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Register cleanup before the first create so a partial setup failure cannot
	// strand a namespace that this test did create.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		for _, namespace := range []string{env.namespaces["work-a"], env.namespaces["work-b"], env.managerNamespace} {
			if err := clientset.CoreV1().Namespaces().Delete(cleanupCtx, namespace, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete test namespace %s: %v", namespace, err)
			}
		}
		_ = env.logFile.Close()
	})
	for _, namespace := range []string{env.managerNamespace, env.namespaces["work-a"], env.namespaces["work-b"]} {
		if _, err := clientset.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create test namespace %s: %v", namespace, err)
		}
	}
	if _, err := clientset.AppsV1().Deployments(env.managerNamespace).Create(ctx, clusterDeployment(env.managerNamespace, config.ConfigMapPodTrafficManager, "manager"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().ConfigMaps(env.managerNamespace).Create(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env.managerNamespace, Name: config.ConfigMapPodTrafficManager}, Data: map[string]string{config.KeyEnvoy: ""}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"work-a", "work-b"} {
		if _, err := clientset.AppsV1().Deployments(env.namespaces[key]).Create(ctx, clusterDeployment(env.namespaces[key], "web", "source"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	env.startRoot()
	store, err := lifecyclestore.Open(env.storePath)
	if err != nil {
		t.Fatal(err)
	}
	env.store = store
	env.svr = env.newUser(store)
	return env
}

func clusterDeployment(namespace, name, role string) *appsv1.Deployment {
	labels := map[string]string{"app": name, "kubevpn-lifecycle-test": role}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](0), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "pause", Image: "busybox:1.36", Command: []string{"sh", "-c", "sleep 3600"}}}}},
		},
	}
}

func (e *clusterLifecycleEnv) startRoot() {
	e.root = &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(e.t.TempDir(), "root.log")}}
	e.root.newDataSession = func(ds *handler.DataSession) handler.DataPlane { return &clusterLifecycleDataSession{DataSession: ds} }
	e.rootRPC, e.rootClient = startResourceLifecycleRPC(e.t, &resourceLifecycleRoot{Server: e.root})
}

func (e *clusterLifecycleEnv) restartRoot() {
	e.rootRPC.Close()
	e.startRoot()
}

func (e *clusterLifecycleEnv) newUser(store lifecycle.Store) *Server {
	svr := &Server{LogFile: e.logFile, resourceStore: store}
	svr.GetClient = func(isSudo bool) (rpc.DaemonClient, error) {
		if isSudo {
			return e.rootClient, nil
		}
		if e.userClient == nil {
			return nil, errors.New("user recovery transport is stopped")
		}
		return e.userClient, nil
	}
	svr.resolveSyncSource = func(ctx context.Context, _ *handler.ConnectOptions, namespace, source string) (string, string, error) {
		deployment, err := e.clientset.AppsV1().Deployments(e.namespaces[namespace]).Get(ctx, "web", metav1.GetOptions{})
		if err != nil {
			return "", "", err
		}
		return source, string(deployment.UID), nil
	}
	svr.resources = lifecycle.NewManager(store, e.adapters(svr))
	return svr
}

func (e *clusterLifecycleEnv) adapters(svr *Server) map[lifecycle.Kind]lifecycle.Adapter {
	hooks := resourceadapter.SyncHooks{
		EnsureClone: func(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			payload := resourceLifecycleSyncPayload(record)
			name := "web-sync-a"
			if payload.WorkloadNamespace == "work-b" {
				name = "web-sync-b"
			}
			namespace := e.namespaces[payload.WorkloadNamespace]
			clone := clusterDeployment(namespace, name, "clone")
			clone.Labels[config.ManageBy] = config.ConfigMapPodTrafficManager
			clone.Labels["owner-ref"] = name
			clone.Labels["origin-workload"] = "web"
			created, err := e.clientset.AppsV1().Deployments(namespace).Create(ctx, clone, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				created, err = e.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
			}
			if err != nil {
				return lifecycle.Observation{}, err
			}
			return lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: namespace, Name: name, UID: string(created.UID), Path: "deployments/" + name}, Health: lifecycle.HealthHealthy}, nil
		},
		EnsureRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			return e.updateManagerConfigMap(ctx, func(cm *v1.ConfigMap) { cm.Annotations[payload.SessionID] = payload.Source })
		},
		DeleteRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			return e.updateManagerConfigMap(ctx, func(cm *v1.ConfigMap) { delete(cm.Annotations, payload.SessionID) })
		},
		DeleteClone: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := resourceLifecycleSyncPayload(record)
			if e.cloneFailures[payload.SessionID] > 0 {
				e.cloneFailures[payload.SessionID]--
				return errors.New("injected cluster clone delete failure")
			}
			err := e.clientset.AppsV1().Deployments(record.ObjectRef.Namespace).Delete(ctx, record.ObjectRef.Name, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		},
		StopWorkers: svr.stopSyncWorkers,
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
		lifecycle.KindConnection: ConnectionAdapter{server: svr, publish: func(_ context.Context, operation *controlSessionOperation) error {
			if err := e.rootConnect(operation.connect); err != nil {
				return err
			}
			svr.registry.add(operation.connect, false)
			return nil
		}},
		lifecycle.KindDataPlane: resourceadapter.RootDataPlane{Client: rootDataPlaneClient{server: svr}},
		lifecycle.KindProxyAttachment: resourceadapter.ProxyAttachment{
			Leave: func(context.Context, *lifecycle.ResourceRecord) error { return nil }, ObserveFunc: storedDisconnectObservation,
		},
		lifecycle.KindManagedSOCKS:   resourceadapter.ManagedSOCKS{Stop: func(context.Context, *lifecycle.ResourceRecord) error { return nil }, ObserveFunc: storedDisconnectObservation},
		lifecycle.KindSyncSession:    resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:      resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:      resourceadapter.SyncRouteAdapter{Hooks: hooks},
		lifecycle.KindTrafficManager: resourceadapter.TrafficManagerAdapter{Clientset: e.clientset},
	}
}

func (e *clusterLifecycleEnv) rootConnect(control *handler.ConnectOptions) error {
	stream, err := e.rootClient.Connect(context.Background())
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.ConnectRequest{ConnectionID: control.ConnectionID, OwnerID: control.OwnerID, Namespace: control.WorkloadNamespace, ManagerNamespace: control.ManagerNamespace, KubeconfigBytes: e.kubeconfig}); err != nil {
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

func (e *clusterLifecycleEnv) connect(id string) error {
	namespace := "work-a"
	if id == fullStoryConnectionB {
		namespace = "work-b"
	}
	control := &handler.ConnectOptions{ConnectionID: id, OwnerID: "owner-" + id, ManagerNamespace: e.managerNamespace, WorkloadNamespace: namespace}
	rawRequest, err := proto.Marshal(&rpc.ConnectRequest{ConnectionID: id, OwnerID: control.OwnerID, Namespace: namespace, ManagerNamespace: e.managerNamespace, KubeconfigBytes: e.kubeconfig})
	if err != nil {
		return err
	}
	control.RequestRaw = rawRequest
	if err = control.InitClient(util.InitFactoryByBytes([]byte(e.kubeconfig), namespace)); err != nil {
		return err
	}
	control.ManagerNamespace = e.managerNamespace
	if err = control.EnsureConfigMapSynced(context.Background()); err != nil {
		return err
	}
	record, err := e.svr.prepareConnectionResource(control)
	if err != nil {
		return err
	}
	if _, err = e.svr.resources.Ensure(withControlSessionOperation(context.Background(), &controlSessionOperation{connect: control}), record); err != nil {
		return err
	}
	e.controls[id] = control
	return e.svr.selectConnection(control)
}

func (e *clusterLifecycleEnv) sync(id string) error {
	namespace := "work-a"
	if id == fullStoryConnectionB {
		namespace = "work-b"
	}
	session := NewSessionLifecycle(nil)
	return e.svr.syncWorkloads(session, &rpc.SyncRequest{Namespace: namespace, Workloads: []string{fullStorySource}, KubeconfigBytes: e.kubeconfig, LocalDir: "/local", RemoteDir: "/remote"}, id)
}

func (e *clusterLifecycleEnv) use(id string) error {
	_, err := e.svr.ConnectionUse(context.Background(), &rpc.ConnectionUseRequest{ConnectionID: id})
	return err
}

func (e *clusterLifecycleEnv) restoreControl(req *rpc.ConnectRequest) error {
	control := &handler.ConnectOptions{ConnectionID: req.ConnectionID, OwnerID: req.OwnerID, ManagerNamespace: req.ManagerNamespace, WorkloadNamespace: req.Namespace}
	if err := e.rootConnect(control); err != nil {
		return err
	}
	if err := control.InitClient(util.InitFactoryByBytes([]byte(req.KubeconfigBytes), req.Namespace)); err != nil {
		return err
	}
	control.ManagerNamespace = req.ManagerNamespace
	if err := control.EnsureConfigMapSynced(context.Background()); err != nil {
		return err
	}
	raw, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	control.RequestRaw = raw
	e.svr.registry.add(control, false)
	e.controls[req.ConnectionID] = control
	return nil
}

func (e *clusterLifecycleEnv) restartUser(ctx context.Context) {
	for _, runtime := range e.svr.syncRuntimes {
		if runtime != nil && runtime.session != nil {
			runtime.session.Teardown()
		}
	}
	store, err := lifecyclestore.Open(e.storePath)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
	e.svr = e.newUser(store)
	e.userRPC, e.userClient = startResourceLifecycleRPC(e.t, &clusterLifecycleUser{env: e})
	e.svr.RestoreAndReconcile(ctx)
}

func (e *clusterLifecycleEnv) updateManagerConfigMap(ctx context.Context, update func(*v1.ConfigMap)) error {
	cm, err := e.clientset.CoreV1().ConfigMaps(e.managerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	update(cm)
	_, err = e.clientset.CoreV1().ConfigMaps(e.managerNamespace).Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

func (e *clusterLifecycleEnv) managerConfigMap(ctx context.Context) *v1.ConfigMap {
	cm, err := e.clientset.CoreV1().ConfigMaps(e.managerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return cm
}

func (e *clusterLifecycleEnv) record(kind lifecycle.Kind, id string) *lifecycle.ResourceRecord {
	return e.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: kind, ID: id}]
}

func (e *clusterLifecycleEnv) assertPhase(kind lifecycle.Kind, id string, phase lifecycle.Phase) {
	e.t.Helper()
	if record := e.record(kind, id); record == nil || record.Phase != phase {
		e.t.Fatalf("%s/%s=%+v, want %s", kind, id, record, phase)
	}
}

func (e *clusterLifecycleEnv) assertClonePresent(workload, name string) {
	e.t.Helper()
	if _, err := e.clientset.AppsV1().Deployments(e.namespaces[workload]).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		e.t.Fatalf("clone %s/%s absent: %v", workload, name, err)
	}
}

func (e *clusterLifecycleEnv) assertCloneAbsent(workload, name string) {
	e.t.Helper()
	if _, err := e.clientset.AppsV1().Deployments(e.namespaces[workload]).Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		e.t.Fatalf("clone %s/%s still exists: %v", workload, name, err)
	}
}

func (e *clusterLifecycleEnv) assertManagerPresent(ctx context.Context) {
	e.t.Helper()
	if _, err := e.clientset.AppsV1().Deployments(e.managerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{}); err != nil {
		e.t.Fatalf("shared manager missing before explicit uninstall: %v", err)
	}
}

func (e *clusterLifecycleEnv) assertNoOrphans(ctx context.Context) {
	e.t.Helper()
	for key, record := range e.store.Snapshot().Resources {
		if (key.Kind == lifecycle.KindSyncClone || key.Kind == lifecycle.KindSyncRoute) && record.Phase != lifecycle.PhaseRemoved {
			e.t.Fatalf("orphan lifecycle record %s=%s", key.String(), record.Phase)
		}
	}
	for _, namespace := range e.namespaces {
		clones, err := e.clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: "kubevpn-lifecycle-test=clone"})
		if err != nil {
			e.t.Fatal(err)
		}
		if len(clones.Items) != 0 {
			e.t.Fatalf("orphan clones in %s: %v", namespace, clones.Items)
		}
	}
	annotations := e.managerConfigMap(ctx).Annotations
	for key := range annotations {
		if _, exists := e.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: key}]; exists {
			e.t.Fatalf("orphan route annotation %s", key)
		}
	}
}

func (e *clusterLifecycleEnv) current() string {
	_, current := e.svr.registry.snapshot()
	return current
}
