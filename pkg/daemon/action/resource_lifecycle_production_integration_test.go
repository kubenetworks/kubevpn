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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kubernetesscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

func TestResourceLifecycleProductionConnectAndProxy(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()

	connectionA := env.connect(ctx, "work-a", "manager-a")
	connectionB := env.connect(ctx, "work-b", "manager-b")
	if connectionA == connectionB || env.rootTransport.connects.Load() != 2 {
		t.Fatalf("connections=%q/%q root connects=%d", connectionA, connectionB, env.rootTransport.connects.Load())
	}
	for _, id := range []string{connectionA, connectionB} {
		record := env.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: id}]
		if record == nil || record.Phase != lifecycle.PhaseActive {
			t.Fatalf("production connection %s=%+v", id, record)
		}
	}

	// Production Proxy self-calls Connect, reuses the existing control/root
	// sessions, resolves the real workload, and dials the manager RPC client.
	proxyA := env.proxy(ctx, "work-a", "manager-a", "v1")
	if proxyA != connectionA || env.rootTransport.connects.Load() != 2 {
		t.Fatalf("proxy A connection=%q root connects=%d", proxyA, env.rootTransport.connects.Load())
	}
	proxyB := env.proxy(ctx, "work-b", "manager-b", "v1")
	if proxyB != connectionB || env.rootTransport.connects.Load() != 2 {
		t.Fatalf("proxy B connection=%q root connects=%d", proxyB, env.rootTransport.connects.Load())
	}
	if got := env.manager.injectCount(); got != 2 {
		t.Fatalf("manager injections=%d, want two", got)
	}
	request := env.manager.injectRequest(0)
	if request.GetNamespace() != "work-a" || request.GetOwnerID() == "" || request.GetLocalTunIPv4() == "" {
		t.Fatalf("production inject request=%v", request)
	}
	status, err := env.userClient.Status(ctx, &rpc.StatusRequest{ConnectionIDs: []string{connectionA}})
	if err != nil || len(status.GetList()) != 1 || len(status.GetList()[0].GetProxyList()) != 1 {
		t.Fatalf("status after production proxy=%v err=%v", status, err)
	}

	// A second attachment on A still reuses the exact same root data plane.
	if got := env.proxy(ctx, "work-a", "manager-a", "v2"); got != connectionA {
		t.Fatalf("reused proxy connection=%q, want %q", got, connectionA)
	}
	if env.rootTransport.connects.Load() != 2 || env.manager.injectCount() != 3 {
		t.Fatalf("reuse root connects=%d injections=%d", env.rootTransport.connects.Load(), env.manager.injectCount())
	}

	// The real Proxy error path returns the manager cause with the established
	// EnvoyInject classification, without creating another root session.
	env.manager.setInjectError(errors.New("injected manager proxy failure"))
	_, err = env.proxyError(ctx, "work-a", "manager-a", "failure")
	if got := exitcode.FromError(err); got != exitcode.EnvoyInjectFailed {
		t.Fatalf("proxy failure exit code=%d, want %d: %v", got, exitcode.EnvoyInjectFailed, err)
	}
	if env.rootTransport.connects.Load() != 2 {
		t.Fatalf("failed proxy created root session: %d", env.rootTransport.connects.Load())
	}
}

type productionAdmissionEnv struct {
	t             *testing.T
	store         *lifecyclestore.FileStore
	clientset     *fake.Clientset
	svr           *Server
	userClient    rpc.DaemonClient
	root          *Server
	rootTransport *productionRootTransport
	rootRPC       *resourceLifecycleRPC
	manager       *productionManagerRPC
	kubeconfig    string
}

type productionDataSession struct {
	*handler.DataSession
	ctx       context.Context
	heartbeat time.Time
}

func (s *productionDataSession) DoConnect(ctx context.Context) error {
	s.ctx, s.heartbeat = ctx, time.Now()
	return nil
}
func (s *productionDataSession) Context() context.Context        { return s.ctx }
func (s *productionDataSession) GetLastHeartbeat() time.Time     { return s.heartbeat }
func (s *productionDataSession) GetLocalTunIP() (string, string) { return "127.0.0.1", "" }
func (s *productionDataSession) StatusSnapshot(context.Context) (handler.SessionStatus, error) {
	return handler.SessionStatus{}, nil
}

type productionRootTransport struct {
	*resourceLifecycleRoot
	connects    atomic.Int32
	statusCalls atomic.Int32
}

func (r *productionRootTransport) Connect(stream rpc.Daemon_ConnectServer) error {
	r.connects.Add(1)
	return r.Server.Connect(stream)
}

func (r *productionRootTransport) Status(ctx context.Context, req *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	r.statusCalls.Add(1)
	return r.Server.Status(ctx, req)
}

func newProductionAdmissionEnv(t *testing.T) *productionAdmissionEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "missing-ambient"))
	originalProcessAlive := sudoProcessAlive
	sudoProcessAlive = func() bool { return true }
	t.Cleanup(func() { sudoProcessAlive = originalProcessAlive })

	objects := []runtime.Object{}
	for _, fixture := range []struct {
		workload, manager string
		uid               types.UID
	}{{"work-a", "manager-a", "00000000-0000-0000-0000-aaaaaaaaaaaa"}, {"work-b", "manager-b", "00000000-0000-0000-0000-bbbbbbbbbbbb"}} {
		objects = append(objects,
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fixture.manager, UID: fixture.uid}},
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fixture.workload, UID: fixture.uid + "-work"}},
			productionManagerDeployment(fixture.manager),
			productionManagerPod(fixture.manager),
			&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: fixture.manager, Name: config.ConfigMapPodTrafficManager}, Data: map[string]string{config.KeyEnvoy: ""}},
			&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: fixture.manager, Name: config.ConfigMapPodTrafficManager}, Spec: v1.ServiceSpec{ClusterIP: "127.0.0.1", Ports: []v1.ServicePort{{Port: config.PortXDS}}}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: fixture.workload, Name: "web", UID: fixture.uid + "-source"}},
		)
	}
	clientset := fake.NewSimpleClientset(objects...)
	api := startProductionAdmissionAPI(t, clientset)
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: production
  cluster: {server: %q}
contexts:
- name: production
  context: {cluster: production, user: production}
current-context: production
users:
- name: production
  user: {token: test}
`, api)
	manager := startProductionManagerRPC(t, clientset)

	env := &productionAdmissionEnv{t: t, clientset: clientset, manager: manager}
	store, err := lifecyclestore.Open(filepath.Join(home, "resources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	env.store = store
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(home, "root.log")}}
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane { return &productionDataSession{DataSession: ds} }
	env.root = root
	env.rootTransport = &productionRootTransport{resourceLifecycleRoot: &resourceLifecycleRoot{Server: root}}
	var rootClient rpc.DaemonClient
	env.rootRPC, rootClient = startResourceLifecycleRPC(t, env.rootTransport)
	t.Cleanup(func() { _ = root.LogFile.Close() })

	logFile := &lumberjack.Logger{Filename: filepath.Join(home, "user.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	env.svr = &Server{LogFile: logFile, resourceStore: store}
	env.svr.GetClient = func(isSudo bool) (rpc.DaemonClient, error) {
		if isSudo {
			return rootClient, nil
		}
		if env.userClient == nil {
			return nil, errors.New("user RPC not ready")
		}
		return env.userClient, nil
	}
	_, env.userClient = startResourceLifecycleRPC(t, env.svr)
	env.kubeconfig = kubeconfig
	return env
}

func productionManagerDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: config.ConfigMapPodTrafficManager},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": config.ConfigMapPodTrafficManager}},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": config.ConfigMapPodTrafficManager}},
				Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "manager", Image: config.Image, Args: []string{"server"}}}},
			},
		},
	}
}

func productionManagerPod(namespace string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: config.ConfigMapPodTrafficManager + "-running", Labels: map[string]string{"app": config.ConfigMapPodTrafficManager}},
		Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "manager", Image: config.Image}}},
		Status:     v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}, ContainerStatuses: []v1.ContainerStatus{{Name: "manager", Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: metav1.Now()}}}}},
	}
}

func (e *productionAdmissionEnv) connect(ctx context.Context, namespace, managerNamespace string) string {
	e.t.Helper()
	stream, err := e.userClient.Connect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	if err = stream.Send(&rpc.ConnectRequest{Namespace: namespace, ManagerNamespace: managerNamespace, KubeconfigBytes: e.kubeconfig, Image: config.Image}); err != nil {
		e.t.Fatal(err)
	}
	_ = stream.CloseSend()
	var id string
	for {
		response, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			e.t.Fatalf("production Connect: %v", recvErr)
		}
		if response.GetConnectionID() != "" {
			id = response.GetConnectionID()
		}
	}
	if id == "" {
		e.t.Fatal("production Connect returned empty ConnectionID")
	}
	return id
}

func (e *productionAdmissionEnv) proxy(ctx context.Context, namespace, managerNamespace, version string) string {
	e.t.Helper()
	_, err := e.proxyError(ctx, namespace, managerNamespace, version)
	if err != nil {
		e.t.Fatalf("production Proxy: %v", err)
	}
	_, current := e.svr.registry.snapshot()
	return current
}

func (e *productionAdmissionEnv) proxyError(ctx context.Context, namespace, managerNamespace, version string) (string, error) {
	stream, err := e.userClient.Proxy(ctx)
	if err != nil {
		return "", err
	}
	if err = stream.Send(&rpc.ProxyRequest{Namespace: namespace, ManagerNamespace: managerNamespace, KubeconfigBytes: e.kubeconfig, Workloads: []string{"deployments/web"}, Headers: map[string]string{"version": version}, Image: config.Image}); err != nil {
		return "", err
	}
	_ = stream.CloseSend()
	for {
		_, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return "", nil
		}
		if recvErr != nil {
			return "", recvErr
		}
	}
}

type productionManagerRPC struct {
	rpc.UnimplementedTunConfigServiceServer
	clientset     *fake.Clientset
	mu            sync.Mutex
	injects       []*rpc.InjectRequest
	leaveCalls    int
	injectErr     error
	injectStarted chan struct{}
	injectRelease chan struct{}
}

func startProductionManagerRPC(t *testing.T, clientset *fake.Clientset) *productionManagerRPC {
	t.Helper()
	manager := &productionManagerRPC{clientset: clientset}
	listener, err := net.Listen("tcp", "127.0.0.1:9002")
	if err != nil {
		t.Fatalf("listen production manager RPC: %v", err)
	}
	server := grpc.NewServer()
	rpc.RegisterTunConfigServiceServer(server, manager)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	return manager
}

func (m *productionManagerRPC) ProxyInject(req *rpc.InjectRequest, stream rpc.TunConfigService_ProxyInjectServer) error {
	m.mu.Lock()
	injectErr := m.injectErr
	m.injects = append(m.injects, proto.Clone(req).(*rpc.InjectRequest))
	started, release := m.injectStarted, m.injectRelease
	m.mu.Unlock()
	if started != nil {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}
	if injectErr != nil {
		return injectErr
	}
	for _, workload := range req.GetWorkloads() {
		if err := m.writeVirtual(stream.Context(), req, workload); err != nil {
			return err
		}
	}
	return nil
}

func (m *productionManagerRPC) writeVirtual(ctx context.Context, req *rpc.InjectRequest, workload string) error {
	managerNamespace := "manager-a"
	if req.GetNamespace() == "work-b" {
		managerNamespace = "manager-b"
	}
	cm, err := m.clientset.CoreV1().ConfigMaps(managerNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		return err
	}
	var virtuals []controlplane.Virtual
	if cm.Data[config.KeyEnvoy] != "" {
		if err = yaml.Unmarshal([]byte(cm.Data[config.KeyEnvoy]), &virtuals); err != nil {
			return err
		}
	}
	uid := strings.TrimPrefix(workload, "deployments/")
	uid = strings.TrimPrefix(uid, "deployments.apps/")
	uid = "deployments.apps." + uid
	for i := range virtuals {
		if virtuals[i].Namespace == req.GetNamespace() && virtuals[i].UID == uid {
			virtuals[i].Rules = append(virtuals[i].Rules, &controlplane.Rule{OwnerID: req.GetOwnerID(), Headers: req.GetHeaders(), LocalTunIPv4: req.GetLocalTunIPv4()})
			return m.updateVirtuals(ctx, managerNamespace, cm, virtuals)
		}
	}
	virtuals = append(virtuals, controlplane.Virtual{SchemaVersion: controlplane.CurrentSchemaVersion, Namespace: req.GetNamespace(), UID: uid, Rules: []*controlplane.Rule{{OwnerID: req.GetOwnerID(), Headers: req.GetHeaders(), LocalTunIPv4: req.GetLocalTunIPv4()}}})
	return m.updateVirtuals(ctx, managerNamespace, cm, virtuals)
}

func (m *productionManagerRPC) updateVirtuals(ctx context.Context, namespace string, cm *v1.ConfigMap, virtuals []controlplane.Virtual) error {
	raw, err := yaml.Marshal(virtuals)
	if err != nil {
		return err
	}
	cm.Data[config.KeyEnvoy] = string(raw)
	_, err = m.clientset.CoreV1().ConfigMaps(namespace).Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

func (m *productionManagerRPC) LeaveInject(req *rpc.InjectRequest, stream rpc.TunConfigService_LeaveInjectServer) error {
	m.mu.Lock()
	m.leaveCalls++
	m.mu.Unlock()
	for _, managerNamespace := range []string{"manager-a", "manager-b"} {
		cm, err := m.clientset.CoreV1().ConfigMaps(managerNamespace).Get(stream.Context(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
		if err != nil {
			continue
		}
		var virtuals []controlplane.Virtual
		if err = yaml.Unmarshal([]byte(cm.Data[config.KeyEnvoy]), &virtuals); err != nil || len(virtuals) == 0 {
			continue
		}
		for i := range virtuals {
			rules := virtuals[i].Rules[:0]
			for _, rule := range virtuals[i].Rules {
				if rule.OwnerID != req.GetOwnerID() {
					rules = append(rules, rule)
				}
			}
			virtuals[i].Rules = rules
		}
		if err = m.updateVirtuals(stream.Context(), managerNamespace, cm, virtuals); err != nil {
			return err
		}
	}
	return nil
}

func (m *productionManagerRPC) injectCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.injects)
}
func (m *productionManagerRPC) injectRequest(index int) *rpc.InjectRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.Clone(m.injects[index]).(*rpc.InjectRequest)
}
func (m *productionManagerRPC) setInjectError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.injectErr = err
}

func startProductionAdmissionAPI(t *testing.T, clientset *fake.Clientset) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if handleProductionDiscovery(w, r) {
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method == http.MethodDelete {
			_ = json.NewEncoder(w).Encode(&metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess})
			return
		}
		if len(parts) >= 4 && parts[0] == "api" && parts[1] == "v1" && parts[2] == "namespaces" {
			handleProductionCore(w, r, clientset, parts)
			return
		}
		if len(parts) >= 6 && parts[0] == "apis" && parts[1] == "apps" && parts[2] == "v1" && parts[3] == "namespaces" && parts[5] == "deployments" {
			if len(parts) == 7 {
				switch r.Method {
				case http.MethodGet:
					deployment, err := clientset.AppsV1().Deployments(parts[4]).Get(r.Context(), parts[6], metav1.GetOptions{})
					writeProductionAPIResult(w, deployment, err)
					return
				case http.MethodPut:
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					var deployment appsv1.Deployment
					if err = runtime.DecodeInto(kubernetesscheme.Codecs.UniversalDecoder(), body, &deployment); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					updated, err := clientset.AppsV1().Deployments(parts[4]).Update(r.Context(), &deployment, metav1.UpdateOptions{})
					writeProductionAPIResult(w, updated, err)
					return
				}
			}
		}
		if len(parts) >= 6 && parts[0] == "apis" && parts[1] == "rbac.authorization.k8s.io" && parts[2] == "v1" && parts[3] == "namespaces" && r.Method == http.MethodPost {
			handleProductionRBACCreate(w, r, clientset, parts)
			return
		}
		http.Error(w, "not found: "+r.URL.Path, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func handleProductionDiscovery(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api":
		writeActionSyncJSON(w, metav1.APIVersions{Versions: []string{"v1"}})
	case "/api/v1":
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "namespaces", Kind: "Namespace"}, {Name: "pods", Namespaced: true, Kind: "Pod"}, {Name: "configmaps", Namespaced: true, Kind: "ConfigMap"}, {Name: "services", Namespaced: true, Kind: "Service"}}})
	case "/apis":
		writeActionSyncJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}, {Name: "rbac.authorization.k8s.io", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"}}}})
	case "/apis/apps/v1":
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
	case "/apis/rbac.authorization.k8s.io/v1":
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "roles", Namespaced: true, Kind: "Role"}, {Name: "rolebindings", Namespaced: true, Kind: "RoleBinding"}}})
	default:
		return false
	}
	return true
}

func handleProductionCore(w http.ResponseWriter, r *http.Request, clientset *fake.Clientset, parts []string) {
	if len(parts) == 4 {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		namespace, err := clientset.CoreV1().Namespaces().Get(r.Context(), parts[3], metav1.GetOptions{})
		writeProductionAPIResult(w, namespace, err)
		return
	}
	if len(parts) < 5 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	namespace, resource := parts[3], parts[4]
	switch resource {
	case "pods":
		if r.Method != http.MethodGet || len(parts) != 5 {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		pods, err := clientset.CoreV1().Pods(namespace).List(r.Context(), metav1.ListOptions{})
		writeProductionAPIResult(w, pods, err)
	case "services":
		if r.Method != http.MethodGet || len(parts) != 6 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		service, err := clientset.CoreV1().Services(namespace).Get(r.Context(), parts[5], metav1.GetOptions{})
		writeProductionAPIResult(w, service, err)
	case "configmaps":
		switch {
		case r.Method == http.MethodGet && len(parts) == 5:
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusOK)
				return
			}
			configMaps, err := clientset.CoreV1().ConfigMaps(namespace).List(r.Context(), metav1.ListOptions{})
			if err != nil {
				writeProductionAPIResult(w, nil, err)
				return
			}
			configMaps.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"}
			configMaps.ResourceVersion = "1"
			writeProductionAPIResult(w, configMaps, nil)
		case r.Method == http.MethodGet && len(parts) == 6:
			configMap, err := clientset.CoreV1().ConfigMaps(namespace).Get(r.Context(), parts[5], metav1.GetOptions{})
			writeProductionAPIResult(w, configMap, err)
		case r.Method == http.MethodPut && len(parts) == 6:
			var configMap v1.ConfigMap
			if err := json.NewDecoder(r.Body).Decode(&configMap); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			updated, err := clientset.CoreV1().ConfigMaps(namespace).Update(r.Context(), &configMap, metav1.UpdateOptions{})
			writeProductionAPIResult(w, updated, err)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func handleProductionRBACCreate(w http.ResponseWriter, r *http.Request, clientset *fake.Clientset, parts []string) {
	namespace, resource := parts[4], parts[5]
	switch resource {
	case "roles":
		var role rbacv1.Role
		if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		created, err := clientset.RbacV1().Roles(namespace).Create(r.Context(), &role, metav1.CreateOptions{})
		writeProductionAPIResult(w, created, err)
	case "rolebindings":
		var binding rbacv1.RoleBinding
		if err := json.NewDecoder(r.Body).Decode(&binding); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		created, err := clientset.RbacV1().RoleBindings(namespace).Create(r.Context(), &binding, metav1.CreateOptions{})
		writeProductionAPIResult(w, created, err)
	default:
		http.Error(w, "unsupported RBAC resource", http.StatusNotFound)
	}
}

func writeProductionAPIResult(w http.ResponseWriter, value any, err error) {
	if apierrors.IsNotFound(err) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	setProductionTypeMeta(value)
	_ = json.NewEncoder(w).Encode(value)
}

func setProductionTypeMeta(value any) {
	switch object := value.(type) {
	case *v1.Namespace:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}
	case *v1.Pod:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
	case *v1.PodList:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}
	case *v1.ConfigMap:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
	case *v1.Service:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}
	case *appsv1.Deployment:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	case *rbacv1.Role:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}
	case *rbacv1.RoleBinding:
		object.TypeMeta = metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}
	}
}
