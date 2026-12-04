package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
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
		registry:  connectionRegistry{list: []handler.Connection{controlB, controlA}, currentID: controlA.ConnectionID},
		GetClient: func(bool) (rpc.DaemonClient, error) { return finalReviewRootClient(t), nil },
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
		GetClient:         func(bool) (rpc.DaemonClient, error) { return finalReviewRootClient(t), nil },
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

func TestConnectionPublicationDoesNotSelectRemovedRuntime(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	connectionA := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	connectionB := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-b"}
	dataPlaneB := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionB.ID}
	if err := store.Update(func(state *lifecycle.State) error {
		state.CurrentConnectionID = connectionA.ID
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionA] = &lifecycle.ResourceRecord{Key: connectionA, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	controlA := &handler.ConnectOptions{ConnectionID: connectionA.ID, ManagerNamespace: "manager"}
	controlB := &handler.ConnectOptions{ConnectionID: connectionB.ID, ManagerNamespace: "manager"}
	svr := &Server{
		registry:   connectionRegistry{list: []handler.Connection{controlA}, currentID: connectionA.ID},
		sudoHealth: map[string]tunIP{},
	}
	started := make(chan struct{})
	release := make(chan struct{})
	blocking := &selectionBlockingStore{Store: store, started: started, release: release, when: func(state lifecycle.State) bool {
		return state.Resources[dataPlaneB] != nil
	}}
	svr.resourceStore = blocking
	adapter := ConnectionAdapter{server: svr, publish: func(context.Context, *controlSessionOperation) error {
		svr.registry.add(controlB, false)
		return nil
	}}
	svr.resources = lifecycle.NewManager(blocking, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	operation := &controlSessionOperation{connect: controlB}
	ensureDone := make(chan error, 1)
	go func() {
		_, err := svr.resources.Ensure(withControlSessionOperation(context.Background(), operation), lifecycle.ResourceRecord{
			Key: connectionB, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, RecoveryPolicy: lifecycle.Recreate,
		})
		ensureDone <- err
	}()
	<-started
	if err := svr.finishConnectionGraphRemoval(connectionB.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-ensureDone; err == nil {
		t.Fatal("publication unexpectedly observed a removed runtime connection")
	}
	if got := store.Snapshot().CurrentConnectionID; got != connectionA.ID {
		t.Fatalf("stored current=%q after publication/removal race, want conn-a", got)
	}
	if _, current := svr.registry.snapshot(); current != connectionA.ID {
		t.Fatalf("runtime current=%q after publication/removal race, want conn-a", current)
	}
}

func TestProxyDoesNotOverwriteConcurrentConnectionUse(t *testing.T) {
	controlA := &handler.ConnectOptions{ConnectionID: "conn-a", ManagerNamespace: "manager"}
	started := make(chan struct{})
	release := make(chan struct{})
	controlB := &proxySelectionConnection{ConnectOptions: &handler.ConnectOptions{ConnectionID: "conn-b", ManagerNamespace: "manager"}, started: started, release: release}
	store := selectionTestStore(controlA, controlB)
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: controlB.ConnectionID}
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: controlB.ConnectionID}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[proxyKey] = &lifecycle.ResourceRecord{Key: proxyKey, Scope: lifecycle.ScopeCluster, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := &proxySelectionPeer{connectionID: controlB.ConnectionID}
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "proxy-selection.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile: logFile, resourceStore: store,
		registry:  connectionRegistry{list: []handler.Connection{controlA, controlB}},
		GetClient: func(bool) (rpc.DaemonClient, error) { return recoveryGRPCClient(t, peer), nil },
	}
	if _, err := svr.ConnectionUse(context.Background(), &rpc.ConnectionUseRequest{ConnectionID: controlB.ConnectionID}); err != nil {
		t.Fatal(err)
	}
	req := &rpc.ProxyRequest{Namespace: "manager", KubeconfigBytes: uninstallIdentityKubeconfig("http://127.0.0.1:1")}
	proxyDone := make(chan error, 1)
	go func() { proxyDone <- svr.Proxy(&proxySelectionStream{ctx: context.Background(), req: req}) }()
	<-started
	if _, err := svr.ConnectionUse(context.Background(), &rpc.ConnectionUseRequest{ConnectionID: controlA.ConnectionID}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-proxyDone; err != nil {
		t.Fatal(err)
	}
	if _, current := svr.registry.snapshot(); current != controlA.ConnectionID {
		t.Fatalf("Proxy overwrote newer runtime selection: current=%q, want conn-a", current)
	}
	if got := store.Snapshot().CurrentConnectionID; got != controlA.ConnectionID {
		t.Fatalf("Proxy left Store/runtime selection mismatch: stored=%q", got)
	}
}

func TestUninstallResolveFailureIsPartialCleanupAndAttemptsManager(t *testing.T) {
	managerDeleted := &atomic.Bool{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			if strings.HasSuffix(r.URL.Path, "/apis/apps/v1/namespaces/manager/deployments/"+config.ConfigMapPodTrafficManager) {
				managerDeleted.Store(true)
			}
			_ = json.NewEncoder(w).Encode(&metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(&metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
			Reason: metav1.StatusReasonBadRequest, Message: "injected resolve failure", Code: http.StatusBadRequest,
		})
	}))
	t.Cleanup(api.Close)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "uninstall-resolve.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{LogFile: logFile, resourceStore: &actionSyncStore{state: lifecycle.NewState()}}
	stream := &uninstallIdentityStream{ctx: context.Background(), req: &rpc.UninstallRequest{
		Namespace: "manager", KubeconfigBytes: uninstallIdentityKubeconfig(api.URL),
	}}

	err := svr.Uninstall(stream)
	if !errors.Is(err, config.ErrCleanupFailed) || !strings.Contains(err.Error(), "injected resolve failure") {
		t.Fatalf("Uninstall error=%v, want cleanup classification and original resolve cause", err)
	}
	if !managerDeleted.Load() {
		t.Fatal("manager deletion was not attempted after resolve failure")
	}
	for _, response := range stream.sent {
		if strings.Contains(response.GetMessage(), "Uninstalled traffic manager") {
			t.Fatalf("partial uninstall emitted overall success: %q", response.GetMessage())
		}
	}
}

func TestReconnectRevalidatesRetainedInstance(t *testing.T) {
	peer := &recoveryPeer{state: StatusOk}
	svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
	other, _ := svr.registry.find("other")
	started := make(chan struct{})
	release := make(chan struct{})
	store := &selectionBlockingStore{Store: selectionTestStore(old, other), target: old.ConnectionID, started: started, release: release}
	svr.resourceStore = store
	done := make(chan error, 1)
	go func() {
		done <- svr.redirectConnectToSudoDaemon(proto.Clone(req).(*rpc.ConnectRequest), &fakeConnectServer{ctx: context.Background(), req: req}, logrus.New())
	}()
	<-started
	// Simulate the Store/runtime mismatch at the exact persistence boundary. The
	// retained Store record remains Active while this runtime instance is gone.
	svr.registry.removeInstance(old)
	close(release)
	if err := <-done; !errors.Is(err, config.ErrConnectionNotFound) {
		t.Fatalf("reconnect error=%v, want ErrConnectionNotFound for stale retained instance", err)
	}
}

type proxySelectionConnection struct {
	*handler.ConnectOptions
	started chan struct{}
	release chan struct{}
}

func (c *proxySelectionConnection) GetRunningPodList(context.Context) ([]v1.Pod, error) {
	return []v1.Pod{{Spec: v1.PodSpec{Containers: []v1.Container{{Image: "test-image"}}}}}, nil
}

func (c *proxySelectionConnection) CreateRemoteInboundPod(context.Context, string, []string, map[string]string, []string, string, string, string) error {
	close(c.started)
	<-c.release
	return nil
}

type proxySelectionPeer struct {
	rpc.UnimplementedDaemonServer
	connectionID string
}

func (p *proxySelectionPeer) Connect(stream rpc.Daemon_ConnectServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&rpc.ConnectResponse{ConnectionID: p.connectionID})
}

func (p *proxySelectionPeer) Status(context.Context, *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	return &rpc.StatusResponse{List: []*rpc.Status{{ConnectionID: p.connectionID, Status: StatusOk, IPv4: "198.18.0.2"}}}, nil
}

type proxySelectionStream struct {
	grpc.ServerStream
	ctx context.Context
	req *rpc.ProxyRequest
}

func (s *proxySelectionStream) Context() context.Context { return s.ctx }
func (s *proxySelectionStream) Recv() (*rpc.ProxyRequest, error) {
	return s.req, nil
}
func (s *proxySelectionStream) RecvMsg(any) error             { return io.EOF }
func (s *proxySelectionStream) Send(*rpc.ProxyResponse) error { return nil }
func (s *proxySelectionStream) SendMsg(message any) error {
	switch typed := message.(type) {
	case *rpc.ConnectResponse:
		return nil
	case *rpc.ProxyResponse:
		return s.Send(typed)
	default:
		return errors.New("unexpected proxy stream message")
	}
}

type selectionBlockingStore struct {
	lifecycle.Store
	target  string
	started chan struct{}
	release chan struct{}
	when    func(lifecycle.State) bool
	once    sync.Once
}

func (s *selectionBlockingStore) Update(fn func(*lifecycle.State) error) error {
	next := s.Store.Snapshot()
	if err := fn(&next); err != nil {
		return err
	}
	blocked := next.CurrentConnectionID == s.target
	if s.when != nil {
		blocked = s.when(next)
	}
	if blocked {
		s.once.Do(func() { close(s.started) })
		<-s.release
	}
	return s.Store.Update(fn)
}

type uninstallIdentityStream struct {
	grpc.ServerStream
	ctx  context.Context
	req  *rpc.UninstallRequest
	sent []*rpc.UninstallResponse
}

func (s *uninstallIdentityStream) Context() context.Context { return s.ctx }
func (s *uninstallIdentityStream) Recv() (*rpc.UninstallRequest, error) {
	return s.req, nil
}
func (s *uninstallIdentityStream) Send(response *rpc.UninstallResponse) error {
	s.sent = append(s.sent, response)
	return nil
}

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
