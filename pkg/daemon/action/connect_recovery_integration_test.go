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
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// The real user handler resolves identity through an HTTP API backed by fake K8s.
// Its retained factory deliberately uses a different endpoint: recovery must not
// depend on the newly created, temporary SSH/API-server tunnel.
func recoveryUserFixture(t *testing.T, cli rpc.DaemonClient) (*Server, *handler.ConnectOptions, *rpc.ConnectRequest) {
	t.Helper()
	cs := fake.NewSimpleClientset(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "00000000-0000-0000-0000-abc123def456"}})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ns, err := cs.CoreV1().Namespaces().Get(r.Context(), "default", metav1.GetOptions{})
		if err != nil {
			t.Error(err)
			http.Error(w, "namespace", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ns)
	}))
	t.Cleanup(api.Close)
	kubeconfig := func(endpoint string) string {
		return fmt.Sprintf(`apiVersion: v1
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
    token: retained-credential
`, endpoint)
	}
	req := &rpc.ConnectRequest{Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: kubeconfig(api.URL), OwnerID: "temporary-owner"}
	original := proto.Clone(req).(*rpc.ConnectRequest)
	original.OwnerID = "original-owner"
	original.ExtraRoute = &rpc.ExtraRoute{ExtraCIDR: []string{"10.12.0.0/16"}}
	raw, err := proto.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	old := handler.NewConnectOptionsForTest(util.InitFactoryByBytes([]byte(kubeconfig("https://127.0.0.1:32123")), "default"), "retained-config", "default")
	old.ConnectionID = "abc123def456"
	old.ManagerNamespace = "default"
	old.OwnerID = "original-owner"
	old.RequestRaw = raw
	old.SetSyncSession("test", &handler.SyncOptions{Workloads: []string{"deployment/web"}})
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "daemon.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	other := &handler.ConnectOptions{ConnectionID: "other"}
	svr := &Server{
		LogFile: logFile, GetClient: func(bool) (rpc.DaemonClient, error) { return cli, nil },
		registry: connectionRegistry{list: []handler.Connection{old, other}}, resourceStore: selectionTestStore(old, other),
	}
	// A cached healthy result must never mask the fresh root verdict.
	svr.sudoHealth = map[string]tunIP{old.ConnectionID: {status: StatusOk}}
	return svr, old, req
}

func TestEnsureControlSession_ManagerDebugIntent(t *testing.T) {
	for _, tt := range []struct {
		name  string
		level logrus.Level
		want  bool
	}{
		{name: "default non-debug", level: logrus.InfoLevel, want: false},
		{name: "explicit debug", level: logrus.DebugLevel, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svr, _, req := recoveryUserFixture(t, recoveryGRPCClient(t, &recoveryPeer{state: StatusOk}))
			req.Level = int32(tt.level)
			operation, err := svr.ensureControlSession(req, &fakeConnectServer{ctx: context.Background()}, logrus.New())
			if err != nil {
				t.Fatal(err)
			}
			defer operation.session.Teardown()
			if operation.connect.ManagerDebug != tt.want {
				t.Fatalf("ManagerDebug = %t, want %t", operation.connect.ManagerDebug, tt.want)
			}
			replay := &rpc.ConnectRequest{}
			if err = proto.Unmarshal(operation.connect.GetRequestRaw(), replay); err != nil {
				t.Fatal(err)
			}
			if replay.Level != req.Level {
				t.Fatalf("persisted request level = %d, want %d", replay.Level, req.Level)
			}
		})
	}
}

type recoveryPeer struct {
	rpc.UnimplementedDaemonServer
	mu              sync.Mutex
	state           string
	connectState    string
	statusErr       error
	connectErr      error
	requests        []*rpc.ConnectRequest
	restores        []bool
	statusCalls     int
	disconnectCalls int
	bounded         bool
}

func (p *recoveryPeer) Status(ctx context.Context, req *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.statusCalls++
	_, p.bounded = ctx.Deadline()
	if p.statusErr != nil {
		return nil, p.statusErr
	}
	if p.state == "absent" {
		return &rpc.StatusResponse{}, nil
	}
	return &rpc.StatusResponse{List: []*rpc.Status{{ConnectionID: "abc123def456", Status: p.state}}}, nil
}
func (p *recoveryPeer) Connect(stream rpc.Daemon_ConnectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.restores = append(p.restores, isConnectionRestore(stream.Context()))
	if p.connectErr != nil {
		err := p.connectErr
		p.mu.Unlock()
		return err
	}
	p.state = p.connectState
	if p.state == "" {
		p.state = StatusOk
	}
	p.mu.Unlock()
	return stream.Send(&rpc.ConnectResponse{ConnectionID: req.ConnectionID})
}
func (p *recoveryPeer) Disconnect(stream rpc.Daemon_DisconnectServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	p.mu.Lock()
	p.disconnectCalls++
	p.mu.Unlock()
	return stream.Send(&rpc.DisconnectResponse{})
}
func recoveryGRPCClient(t *testing.T, server rpc.DaemonServer) rpc.DaemonClient {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	g := grpc.NewServer()
	rpc.RegisterDaemonServer(g, server)
	go func() { _ = g.Serve(listener) }()
	cc, err := grpc.NewClient("passthrough:///recovery", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close(); g.Stop(); _ = listener.Close() })
	return rpc.NewDaemonClient(cc)
}

func TestConnectRecovery_UserRetainsControlAndOriginalEndpoint(t *testing.T) {
	for _, initial := range []string{StatusFailed, "absent", StatusOk, StatusUnhealthy} {
		t.Run(initial, func(t *testing.T) {
			peer := &recoveryPeer{state: initial}
			svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
			originalSync := old.GetSyncSessions()["test"]
			other := svr.registry.list[1]
			lifecycle := NewSessionLifecycle(logrus.New())
			defer lifecycle.Teardown()
			old.AddRollbackFunc(func() error { lifecycle.Teardown(); return nil })
			for i := 0; i < 2; i++ {
				stream := &fakeConnectServer{ctx: context.Background(), req: req}
				if err := svr.redirectConnectToSudoDaemon(proto.Clone(req).(*rpc.ConnectRequest), stream, logrus.New()); err != nil {
					t.Fatal(err)
				}
				if len(svr.registry.list) != 2 || svr.registry.list[0] != old || svr.registry.list[1] != other || old.GetSyncSessions()["test"] != originalSync || lifecycle.Ctx.Err() != nil {
					t.Fatal("recovery replaced/cleaned control metadata, SSH lifecycle, or sibling")
				}
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if peer.statusCalls != 2 || !peer.bounded {
				t.Fatalf("expected fresh bounded root queries, calls=%d bounded=%v", peer.statusCalls, peer.bounded)
			}
			want := 0
			if initial == StatusFailed || initial == "absent" {
				want = 1
			}
			if len(peer.requests) != want {
				t.Fatalf("root Connect calls=%d, want %d", len(peer.requests), want)
			}
			if want != 0 {
				forwarded := peer.requests[0]
				rest, err := util.InitFactoryByBytes([]byte(forwarded.KubeconfigBytes), "default").ToRESTConfig()
				if err != nil {
					t.Fatal(err)
				}
				if rest.Host != "https://127.0.0.1:32123" || rest.BearerToken != "retained-credential" || forwarded.OwnerID != old.OwnerID || forwarded.ConnectionID != old.ConnectionID {
					t.Fatal("recovery lost original endpoint, authentication, or ownership")
				}
				if len(forwarded.GetExtraRoute().GetExtraCIDR()) != 1 {
					t.Fatal("recovery lost original connect options")
				}
			}
		})
	}
}

func TestConnectRecovery_ManagedSocksReconcile(t *testing.T) {
	t.Run("restarts a stopped listener without rebuilding root", func(t *testing.T) {
		peer := &recoveryPeer{state: StatusOk}
		svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
		req.EnableSocks = true
		req.SocksEgress = true
		req.SocksListen = "127.0.0.1:0"
		if err := svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background(), req: req}, logrus.New()); err != nil {
			t.Fatal(err)
		}
		if addr := old.GetSocksListenAddr(); addr == "" || !portAccepting(addr) {
			t.Fatalf("managed SOCKS was not restored on existing control session: %q", addr)
		}
		peer.mu.Lock()
		rootConnects := len(peer.requests)
		peer.mu.Unlock()
		if rootConnects != 0 {
			t.Fatalf("healthy root session was rebuilt %d times", rootConnects)
		}
		var retained rpc.ConnectRequest
		if err := proto.Unmarshal(old.RequestRaw, &retained); err != nil {
			t.Fatal(err)
		}
		if !retained.GetEnableSocks() || !retained.GetSocksEgress() || retained.GetSocksListen() != req.GetSocksListen() {
			t.Fatalf("retained replay request lost new SOCKS options: %v", &retained)
		}
		old.Cleanup(context.Background())
	})

	t.Run("bind failure retains the existing VPN", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		peer := &recoveryPeer{state: StatusOk}
		svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
		req.EnableSocks = true
		req.SocksEgress = true
		req.SocksListen = listener.Addr().String()
		err = svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background(), req: req}, logrus.New())
		if err == nil {
			t.Fatal("expected SOCKS bind failure")
		}
		if current, _ := svr.registry.find(old.ConnectionID); current != old {
			t.Fatal("SOCKS bind failure replaced or removed the retained control session")
		}
		peer.mu.Lock()
		rootConnects := len(peer.requests)
		peer.mu.Unlock()
		if rootConnects != 0 {
			t.Fatalf("healthy root session was rebuilt %d times after bind failure", rootConnects)
		}
	})
}

func TestConnectRecovery_StatusErrorIsNotSuccess(t *testing.T) {
	peer := &recoveryPeer{statusErr: status.Error(codes.Unavailable, "temporary root failure")}
	svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
	err := svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background()}, logrus.New())
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected root Status failure, got %v", err)
	}
	if len(svr.registry.list) != 2 || svr.registry.list[0] != old || old.GetSyncSessions()["test"] == nil {
		t.Fatal("transient failure discarded metadata")
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.requests) != 0 {
		t.Fatal("transient Status failure triggered rebuilding")
	}
}

func TestConnectRecovery_RebuildFailureCanRetry(t *testing.T) {
	peer := &recoveryPeer{state: StatusFailed, connectErr: status.Error(codes.PermissionDenied, "authentication failed")}
	svr, old, req := recoveryUserFixture(t, recoveryGRPCClient(t, peer))
	err := svr.redirectConnectToSudoDaemon(proto.Clone(req).(*rpc.ConnectRequest), &fakeConnectServer{ctx: context.Background()}, logrus.New())
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("rebuild error hidden: %v", err)
	}
	if len(svr.registry.list) != 2 || svr.registry.list[0] != old || old.GetSyncSessions()["test"] == nil {
		t.Fatal("failed recovery discarded control state")
	}
	peer.mu.Lock()
	peer.connectErr = nil
	peer.mu.Unlock()
	if err := svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background()}, logrus.New()); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.requests) != 2 {
		t.Fatal("explicit retry did not rebuild")
	}
}

func TestConnectRecovery_TerminalStatusOverridesTun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &terminalTestSession{DataSession: &handler.DataSession{ConnectionID: "terminal"}, ctx: ctx}
	// A live session with stale heartbeats remains unhealthy, not terminal.
	if got := resolveStatus(s, nil, true); got != StatusUnhealthy {
		t.Fatalf("live status=%s", got)
	}
	cancel()
	if got := resolveStatus(s, nil, true); got != StatusFailed {
		t.Fatalf("terminal session with lingering TUN reported %s", got)
	}
}

type recoveryDataSession struct {
	*handler.DataSession
	ctx            context.Context
	cleanupStarted chan struct{}
	cleanupRelease chan struct{}
	once           sync.Once
	heartbeat      time.Time
	configMapErr   error
	cleanupErr     error
	doConnectErr   error
}

func (s *recoveryDataSession) DoConnect(ctx context.Context) error {
	s.ctx = ctx
	s.heartbeat = time.Now()
	return s.doConnectErr
}
func (s *recoveryDataSession) Context() context.Context        { return s.ctx }
func (s *recoveryDataSession) GetLastHeartbeat() time.Time     { return s.heartbeat }
func (s *recoveryDataSession) GetLocalTunIP() (string, string) { return "127.0.0.1", "" }
func (s *recoveryDataSession) StatusSnapshot(context.Context) (handler.SessionStatus, error) {
	return handler.SessionStatus{}, s.configMapErr
}
func (s *recoveryDataSession) Cleanup(ctx context.Context) error {
	s.once.Do(func() {
		if s.cleanupStarted != nil {
			close(s.cleanupStarted)
			<-s.cleanupRelease
		}
	})
	return s.DataSession.Cleanup(ctx)
}

func TestFinalReviewRecoveryCleanupReturnsUnderlyingErrorEveryCall(t *testing.T) {
	session := &recoveryDataSession{DataSession: &handler.DataSession{ConnectionID: "cleanup-error"}}
	cleanupErr := errors.New("underlying cleanup failure")
	session.AddRollbackFunc(func() error { return cleanupErr })
	for call := 1; call <= 2; call++ {
		if err := session.Cleanup(context.Background()); !errors.Is(err, cleanupErr) {
			t.Fatalf("cleanup call %d error = %v, want underlying cause", call, err)
		}
	}
}

func finalReviewRootConnect(cli rpc.DaemonClient, req *rpc.ConnectRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := cli.Connect(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(req); err != nil {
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

func finalReviewRPCErrorContains(err, cause error) bool {
	return err != nil && cause != nil && strings.Contains(err.Error(), cause.Error())
}

func TestFinalReviewRootFailedReplacementRetainsOldSession(t *testing.T) {
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root-replacement.log")}}
	t.Cleanup(func() { _ = root.LogFile.Close() })
	var built []*recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		session := &recoveryDataSession{DataSession: ds}
		session.AddRollbackFunc(func() error { return session.cleanupErr })
		built = append(built, session)
		return session
	}
	cli := recoveryGRPCClient(t, root)
	req := &rpc.ConnectRequest{ConnectionID: "root-replace", Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: actionSyncKubeconfig}
	if err := finalReviewRootConnect(cli, req); err != nil {
		t.Fatal(err)
	}
	old := built[0]
	cleanupErr := errors.New("replacement cleanup failed")
	old.cleanupErr = cleanupErr
	cancel, cancelFunc := context.WithCancel(context.Background())
	cancelFunc()
	old.ctx = cancel

	err := finalReviewRootConnect(cli, req)
	if !finalReviewRPCErrorContains(err, cleanupErr) {
		t.Fatalf("replacement Connect error = %v, want cleanup cause", err)
	}
	if current, _ := root.registry.find(req.ConnectionID); current != old || len(built) != 1 {
		t.Fatal("failed replacement discarded old identity or allocated a duplicate")
	}
	old.cleanupErr = nil
	if err = finalReviewRootConnect(cli, req); err != nil {
		t.Fatal(err)
	}
	if current, _ := root.registry.find(req.ConnectionID); current == old || len(built) != 2 {
		t.Fatal("successful retry did not replace the old session exactly once")
	}
}

func TestFinalReviewRootRetainsPartialDataSessionForRetry(t *testing.T) {
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root-partial.log")}}
	t.Cleanup(func() { _ = root.LogFile.Close() })
	var built []*recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		session := &recoveryDataSession{DataSession: ds}
		session.AddRollbackFunc(func() error { return session.cleanupErr })
		built = append(built, session)
		return session
	}
	cli := recoveryGRPCClient(t, root)
	req := &rpc.ConnectRequest{ConnectionID: "root-partial", Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: actionSyncKubeconfig}
	connectErr := errors.New("data plane initialization failed")
	cleanupErr := errors.New("partial cleanup failed")
	var first *recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		session := &recoveryDataSession{DataSession: ds, doConnectErr: connectErr, cleanupErr: cleanupErr}
		session.AddRollbackFunc(func() error { return session.cleanupErr })
		built = append(built, session)
		return session
	}
	err := finalReviewRootConnect(cli, req)
	if !finalReviewRPCErrorContains(err, connectErr) || !finalReviewRPCErrorContains(err, cleanupErr) {
		t.Fatalf("partial Connect error = %v, want initialization and cleanup causes", err)
	}
	partial, _ := root.registry.find(req.ConnectionID)
	if partial == nil || len(built) != 1 {
		t.Fatal("failed partial DataSession lost its retry identity")
	}
	first = built[0]
	err = finalReviewRootConnect(cli, req)
	if !finalReviewRPCErrorContains(err, cleanupErr) || len(built) != 1 {
		t.Fatalf("partial retry error = %v, built = %d; want cleanup retry without duplicate", err, len(built))
	}
	first.doConnectErr = nil
	first.cleanupErr = nil
	connectErr = nil
	cleanupErr = nil
	if err = finalReviewRootConnect(cli, req); err != nil {
		t.Fatal(err)
	}
	if current, _ := root.registry.find(req.ConnectionID); current == first || len(built) != 2 {
		t.Fatal("partial retry did not publish exactly one healthy replacement")
	}
}

func TestFinalReviewRootRetainsInitializationCleanupFailure(t *testing.T) {
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root-init-cleanup.log")}}
	t.Cleanup(func() { _ = root.LogFile.Close() })
	cleanupErr := errors.New("initialization cleanup failed")
	var built []*recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		session := &recoveryDataSession{DataSession: ds, cleanupErr: cleanupErr}
		session.AddRollbackFunc(func() error { return session.cleanupErr })
		built = append(built, session)
		return session
	}
	cli := recoveryGRPCClient(t, root)
	req := &rpc.ConnectRequest{ConnectionID: "root-init-partial", Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: "not-a-kubeconfig"}
	err := finalReviewRootConnect(cli, req)
	if !finalReviewRPCErrorContains(err, cleanupErr) {
		t.Fatalf("initialization Connect error = %v, want cleanup cause", err)
	}
	partial, _ := root.registry.find(req.ConnectionID)
	if partial == nil || len(built) != 1 {
		t.Fatal("initialization cleanup failure lost the partial DataSession")
	}
	err = finalReviewRootConnect(cli, req)
	if !finalReviewRPCErrorContains(err, cleanupErr) || len(built) != 1 {
		t.Fatalf("initialization retry error = %v, built = %d", err, len(built))
	}
}

func TestFinalReviewSuccessfulRootDisconnectClearsPartialMarker(t *testing.T) {
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root-marker.log")}}
	t.Cleanup(func() { _ = root.LogFile.Close() })
	cleanupErr := errors.New("partial marker cleanup")
	var partial *recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		partial = &recoveryDataSession{DataSession: ds, doConnectErr: errors.New("partial startup"), cleanupErr: cleanupErr}
		partial.AddRollbackFunc(func() error { return partial.cleanupErr })
		return partial
	}
	cli := recoveryGRPCClient(t, root)
	req := &rpc.ConnectRequest{ConnectionID: "partial-marker", Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: actionSyncKubeconfig}
	if err := finalReviewRootConnect(cli, req); !finalReviewRPCErrorContains(err, cleanupErr) {
		t.Fatalf("partial Connect error = %v", err)
	}
	if _, ok := root.partialDataSessions[partial]; !ok {
		t.Fatal("partial session marker was not retained")
	}
	root.registry.add(&handler.DataSession{ConnectionID: "remaining-marker-test"}, false)
	partial.cleanupErr = nil
	connectionID := req.ConnectionID
	if err := root.Disconnect(&disconnectGraphStream{ctx: context.Background(), req: &rpc.DisconnectRequest{ConnectionID: &connectionID}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := root.partialDataSessions[partial]; ok {
		t.Fatal("successful direct Disconnect leaked the obsolete partial-session marker")
	}
	if current, _ := root.registry.find(connectionID); current != nil {
		t.Fatal("successful direct Disconnect retained the partial runtime")
	}
}

func TestConnectRecovery_RootSerializedReplacement(t *testing.T) {
	root := &Server{IsSudo: true, LogFile: &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "root.log")}}
	t.Cleanup(func() { _ = root.LogFile.Close() })
	var built []*recoveryDataSession
	root.newDataSession = func(ds *handler.DataSession) handler.DataPlane {
		s := &recoveryDataSession{DataSession: ds, heartbeat: time.Now()}
		built = append(built, s)
		return s
	}
	cli := recoveryGRPCClient(t, root)
	user, control, req := recoveryUserFixture(t, cli)
	rootReq := proto.Clone(req).(*rpc.ConnectRequest)
	rootReq.ConnectionID = control.ConnectionID
	rootReq.OwnerID = control.OwnerID
	connect := func(req *rpc.ConnectRequest) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := cli.Connect(ctx)
		if err != nil {
			return err
		}
		if err = stream.Send(req); err != nil {
			return err
		}
		_ = stream.CloseSend()
		for {
			_, err = stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := connect(rootReq); err != nil {
		t.Fatal(err)
	}
	otherReq := proto.Clone(rootReq).(*rpc.ConnectRequest)
	otherReq.ConnectionID = "other"
	if err := connect(otherReq); err != nil {
		t.Fatal(err)
	}
	old, other := built[0], built[1]
	old.cleanupStarted = make(chan struct{})
	old.cleanupRelease = make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(old.cleanupRelease) }) })
	// This is the terminal cancellation observed by DataSession after manager failure.
	canceled, cancel := context.WithCancel(context.Background())
	old.ctx = canceled
	old.configMapErr = fmt.Errorf("cache stopped during terminal cleanup")
	cancel()
	cleanupDone := make(chan struct{})
	go func() { old.Cleanup(context.Background()); close(cleanupDone) }()
	<-old.cleanupStarted
	snapshot, err := cli.Status(context.Background(), &rpc.StatusRequest{ConnectionIDs: []string{control.ConnectionID}})
	if err != nil || len(snapshot.GetList()) != 1 || snapshot.List[0].Status != StatusFailed {
		t.Fatalf("terminal root verdict: %v %v", snapshot, err)
	}
	all, err := cli.Status(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range all.List {
		if entry.ConnectionID == control.ConnectionID && entry.Status != StatusFailed {
			t.Fatal("proxy rendering error masked terminal status")
		}
	}
	// User explicit connect and a concurrent direct root replay contend for one slot.
	result := make(chan error, 2)
	go func() {
		result <- user.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background()}, logrus.New())
	}()
	go func() { result <- connect(rootReq) }()
	select {
	case err := <-result:
		t.Fatalf("connect returned before old cleanup joined: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Status must remain responsive while cleanup waits (connMu is not held).
	statusCtx, statusCancel := context.WithTimeout(context.Background(), time.Second)
	_, err = cli.Status(statusCtx, &rpc.StatusRequest{ConnectionIDs: []string{"other"}})
	statusCancel()
	if err != nil {
		t.Fatalf("cleanup blocked registry readers: %v", err)
	}
	release.Do(func() { close(old.cleanupRelease) })
	for i := 0; i < 2; i++ {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reconnect did not complete")
		}
	}
	<-cleanupDone
	replacement, _ := root.registry.find(control.ConnectionID)
	// Simulate a delayed registry retirement using the originally observed instance.
	root.registry.removeInstance(old)
	retained, _ := root.registry.find(control.ConnectionID)
	sibling, _ := root.registry.find("other")
	members, _ := root.registry.snapshot()
	count := len(members)
	if len(built) != 3 || replacement == old || retained != replacement || sibling != other || count != 2 {
		t.Fatal("replacement duplicated, erased by delayed retirement, or removed sibling")
	}
	if user.registry.list[0] != control || control.GetSyncSessions()["test"] == nil {
		t.Fatal("control metadata lost")
	}
	if err := connect(rootReq); err != nil {
		t.Fatal(err)
	}
	if len(built) != 3 {
		t.Fatal("healthy replay created duplicate")
	}
	built[2].heartbeat = time.Time{}
	if err := connect(rootReq); err != nil {
		t.Fatal(err)
	}
	if len(built) != 3 {
		t.Fatal("live unhealthy session was replaced")
	}
	// No physical TUN is created: the seam replaces only data-plane startup/cleanup;
	// root request parsing, client initialization, status, registry and gRPC are real.
	for _, s := range built {
		s.Cleanup(context.Background())
	}
}

func TestConnectRecovery_StatusTimeoutPreservesControl(t *testing.T) {
	original := config.SudoStatusTimeout
	config.SudoStatusTimeout = 30 * time.Millisecond
	defer func() { config.SudoStatusTimeout = original }()
	svr, old, req := recoveryUserFixture(t, &blockingStatusClient{})
	start := time.Now()
	err := svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background()}, logrus.New())
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("unbounded or successful stalled Status: %v", err)
	}
	if len(svr.registry.list) != 2 || svr.registry.list[0] != old || old.GetSyncSessions()["test"] == nil {
		t.Fatal("timeout discarded control state")
	}
}
