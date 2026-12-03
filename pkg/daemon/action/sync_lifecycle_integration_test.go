package action

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

const actionSyncConnectionID = "sync-connection"

type actionSyncStore struct {
	mu    sync.Mutex
	state lifecycle.State
}

func (s *actionSyncStore) Snapshot() lifecycle.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Clone()
}

func (s *actionSyncStore) Update(fn func(*lifecycle.State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	if err := lifecycle.ValidateState(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

type actionSyncPeer struct {
	rpc.DaemonClient
}

func (p *actionSyncPeer) Connect(context.Context, ...grpc.CallOption) (rpc.Daemon_ConnectClient, error) {
	return &actionConnectClient{}, nil
}

type actionConnectClient struct {
	rpc.Daemon_ConnectClient
	received bool
}

func (c *actionConnectClient) Send(*rpc.ConnectRequest) error { return nil }
func (c *actionConnectClient) CloseSend() error               { return nil }
func (c *actionConnectClient) Recv() (*rpc.ConnectResponse, error) {
	if c.received {
		return nil, io.EOF
	}
	c.received = true
	return &rpc.ConnectResponse{ConnectionID: actionSyncConnectionID}, nil
}
func (c *actionConnectClient) RecvMsg(message any) error {
	response, err := c.Recv()
	if err != nil {
		return err
	}
	message.(*rpc.ConnectResponse).ConnectionID = response.ConnectionID
	return nil
}

type actionSyncServer struct {
	grpc.ServerStream
	ctx      context.Context
	req      *rpc.SyncRequest
	received bool
	sent     []*rpc.SyncResponse
}

func (s *actionSyncServer) Context() context.Context { return s.ctx }
func (s *actionSyncServer) RecvMsg(any) error        { return io.EOF }
func (s *actionSyncServer) SendMsg(message any) error {
	return s.Send(message.(*rpc.SyncResponse))
}
func (s *actionSyncServer) Send(response *rpc.SyncResponse) error {
	s.sent = append(s.sent, response)
	return nil
}
func (s *actionSyncServer) Recv() (*rpc.SyncRequest, error) {
	if s.received {
		return nil, io.EOF
	}
	s.received = true
	return s.req, nil
}

type actionUnsyncServer struct {
	grpc.ServerStream
	ctx      context.Context
	req      *rpc.UnsyncRequest
	received bool
}

func (s *actionUnsyncServer) Context() context.Context { return s.ctx }
func (s *actionUnsyncServer) Send(*rpc.UnsyncResponse) error {
	return nil
}
func (s *actionUnsyncServer) Recv() (*rpc.UnsyncRequest, error) {
	if s.received {
		return nil, io.EOF
	}
	s.received = true
	return s.req, nil
}

type actionSyncEnv struct {
	svr            *Server
	control        *handler.ConnectOptions
	manager        *lifecycle.Manager
	uids           map[string]string
	failures       map[string]bool
	deleteFailures map[string]bool

	mu     sync.Mutex
	events []string
}

func newActionSyncEnv(t *testing.T) *actionSyncEnv {
	t.Helper()
	store := &actionSyncStore{state: lifecycle.NewState()}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: actionSyncConnectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: actionSyncConnectionID}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	control := &handler.ConnectOptions{ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work"}
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "daemon.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	env := &actionSyncEnv{control: control, uids: map[string]string{}, failures: map[string]bool{}, deleteFailures: map[string]bool{}}
	hooks := resourceadapter.SyncHooks{
		EnsureClone: func(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			payload := actionSyncPayload(t, record)
			target := "deployments/" + strings.TrimPrefix(payload.Source, "deployments/") + "-sync-" + strings.TrimPrefix(payload.Source, "deployments/")
			env.record("clone:" + payload.Source)
			observation := lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: payload.WorkloadNamespace, Name: strings.TrimPrefix(target, "deployments/"), UID: "clone-" + payload.SourceUID, Path: target}, Health: lifecycle.HealthHealthy}
			if env.failures[payload.Source] {
				return observation, errors.New("injected clone failure")
			}
			return observation, nil
		},
		EnsureRoute: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			env.record("route:" + actionSyncPayload(t, record).Source)
			return nil
		},
		DeleteRoute: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			source := actionSyncPayload(t, record).Source
			env.record("leave:" + source)
			if env.deleteFailures[source] {
				return errors.New("injected route deletion failure")
			}
			return nil
		},
		DeleteClone: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			env.record("delete:" + record.ObjectRef.Path)
			return nil
		},
		StopWorkers: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			env.record("stop:" + actionSyncPayload(t, record).SessionID)
			return nil
		},
		Observe: func(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health}, nil
		},
	}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindSyncSession: resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:   resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:   resourceadapter.SyncRouteAdapter{Hooks: hooks},
	})
	env.manager = manager
	env.svr = &Server{
		LogFile: logFile, GetClient: func(bool) (rpc.DaemonClient, error) { return &actionSyncPeer{}, nil },
		registry: connectionRegistry{list: []handler.Connection{control}, currentID: actionSyncConnectionID}, resources: manager, resourceStore: store,
		resolveSyncSource: func(_ context.Context, _ *handler.ConnectOptions, source string) (string, string, error) {
			canonical := source
			if strings.HasPrefix(source, "deployment/") {
				canonical = "deployments/" + strings.TrimPrefix(source, "deployment/")
			}
			uid := env.uids[canonical]
			if uid == "" {
				uid = "uid-" + canonical
				env.uids[canonical] = uid
			}
			return canonical, uid, nil
		},
	}
	return env
}

func actionSyncPayload(t *testing.T, record *lifecycle.ResourceRecord) lifecyclestore.SyncPayload {
	t.Helper()
	var payload lifecyclestore.SyncPayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (e *actionSyncEnv) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *actionSyncEnv) Events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func (e *actionSyncEnv) sync(workloads ...string) error {
	return e.svr.Sync(&actionSyncServer{ctx: context.Background(), req: &rpc.SyncRequest{
		Namespace: "work", Workloads: workloads, KubeconfigBytes: actionSyncKubeconfig,
		Headers: map[string]string{"x-user": "alice"}, LocalDir: "/local", RemoteDir: "/remote",
	}})
}

func (e *actionSyncEnv) unsync(workloads ...string) error {
	return e.svr.Unsync(&actionUnsyncServer{ctx: context.Background(), req: &rpc.UnsyncRequest{Workloads: workloads}})
}

func TestSyncRPCMultipleSourcesDuplicateAndSelectiveUnsync(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	if got := len(env.control.GetSyncSessions()); got != 2 {
		t.Fatalf("sessions=%d", got)
	}
	sessionAID := lifecycle.StableID(actionSyncConnectionID, "deployments/a")
	optionsA := env.control.GetSyncSessions()[sessionAID]
	if optionsA == nil || optionsA.TargetWorkloadNames["deployments/a"] != "deployments/a-sync-a" {
		t.Fatalf("session A metadata=%+v", optionsA)
	}
	if optionsA.LocalDir != "/local" || optionsA.RemoteDir != "/remote" || optionsA.Headers["x-user"] != "alice" {
		t.Fatalf("request configuration was not retained: %+v", optionsA)
	}
	if err := env.sync("deployments/a"); !errors.Is(err, lifecycle.ErrAlreadyExists) {
		t.Fatalf("duplicate sync must return ErrAlreadyExists: %v", err)
	} else if got := exitcode.FromError(err); got != exitcode.AlreadyExists {
		t.Fatalf("duplicate sync exit code=%d, want %d", got, exitcode.AlreadyExists)
	}
	env.uids["deployments/a"] = "different-uid"
	if err := env.sync("deployments/a"); !errors.Is(err, lifecycle.ErrResourceConflict) {
		t.Fatalf("same-name source with another UID must conflict: %v", err)
	}

	beforeUnsync := len(env.Events())
	sharedParent := env.svr.getSyncRuntime(sessionAID).parent
	if err := env.unsync("deployments/a", "deployments/a-sync-a"); err != nil {
		t.Fatal(err)
	}
	cleanupEvents := env.Events()[beforeUnsync:]
	if got := len(env.control.GetSyncSessions()); got != 1 {
		t.Fatalf("remaining sessions=%d", got)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "deployments/b")] == nil {
		t.Fatal("selective unsync removed the unselected session")
	}
	if sharedParent.Ctx.Err() != nil {
		t.Fatal("shared sync parent ended while session B still owned it")
	}
	assertActionEventOrder(t, cleanupEvents, "leave:deployments/a", "delete:deployments/a-sync-a", "stop:"+sessionAID)
	stopCalls := 0
	for _, event := range cleanupEvents {
		if event == "stop:"+sessionAID {
			stopCalls++
		}
		if strings.Contains(event, "deployments/b") {
			t.Fatalf("unsync A affected B: %s", event)
		}
	}
	if stopCalls != 1 {
		t.Fatalf("duplicate source/clone selectors stopped the session %d times", stopCalls)
	}
	if err := env.sync("deployments/a"); err != nil {
		t.Fatalf("sync after unsync: %v", err)
	}
	if err := env.unsync("deployments/b"); err != nil {
		t.Fatal(err)
	}
	if sharedParent.Ctx.Err() == nil {
		t.Fatal("shared sync parent was not torn down after its last session was removed")
	}
}

func TestSyncRPCPartialFailureKeepsEarlierSession(t *testing.T) {
	env := newActionSyncEnv(t)
	env.failures["deployments/b"] = true
	err := env.sync("deployments/a", "deployments/b")
	if err == nil || !strings.Contains(err.Error(), "injected clone failure") {
		t.Fatalf("partial failure was not returned: %v", err)
	}
	if got := len(env.control.GetSyncSessions()); got != 1 {
		t.Fatalf("only A may be registered after B fails, got %d", got)
	}
	snapshot := env.manager.Snapshot()
	for source, want := range map[string]lifecycle.Phase{"deployments/a": lifecycle.PhaseActive, "deployments/b": lifecycle.PhaseCleanupPending} {
		record := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID(actionSyncConnectionID, source)}]
		if record == nil || record.Phase != want {
			t.Fatalf("%s record=%+v, want %s", source, record, want)
		}
	}
	cloneB := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: lifecycle.StableID(actionSyncConnectionID, "deployments/b")}]
	if cloneB == nil || cloneB.ObjectRef.IsZero() || cloneB.Phase != lifecycle.PhaseCleanupPending {
		t.Fatalf("B clone cleanup state=%+v", cloneB)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "deployments/a")] == nil {
		t.Fatal("B failure removed A runtime metadata")
	}
}

func TestUnsyncRPCAcceptsOriginalSourceAlias(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployment/a"); err != nil {
		t.Fatal(err)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "deployments/a")] == nil {
		t.Fatal("canonical source session was not registered")
	}
	if err := env.unsync("deployment/a"); err != nil {
		t.Fatal(err)
	}
	if got := len(env.control.GetSyncSessions()); got != 0 {
		t.Fatalf("original source alias did not select its session: %d remaining", got)
	}
}

func TestUnsyncRPCFailureRetainsOnlyFailedSession(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	env.deleteFailures["deployments/a"] = true
	if err := env.unsync("deployments/a", "deployments/b"); err == nil || !strings.Contains(err.Error(), "injected route deletion failure") {
		t.Fatalf("route deletion failure was not returned: %v", err)
	}
	sessions := env.control.GetSyncSessions()
	sessionAID := lifecycle.StableID(actionSyncConnectionID, "deployments/a")
	sessionBID := lifecycle.StableID(actionSyncConnectionID, "deployments/b")
	if sessions[sessionAID] == nil || sessions[sessionBID] != nil {
		t.Fatalf("failed A must remain and successful B must be removed: %v", sessions)
	}
	if env.svr.getSyncRuntime(sessionAID) == nil || env.svr.getSyncRuntime(sessionBID) != nil {
		t.Fatal("runtime metadata was not removed only after successful deletion")
	}
	if got := env.manager.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionAID}].Phase; got != lifecycle.PhaseCleanupPending {
		t.Fatalf("failed session phase=%s", got)
	}
	env.deleteFailures["deployments/a"] = false
	if err := env.unsync("deployments/a"); err != nil {
		t.Fatalf("retry cleanup: %v", err)
	}
	if env.control.GetSyncSessions()[sessionAID] != nil || env.svr.getSyncRuntime(sessionAID) != nil {
		t.Fatal("successful retry did not remove A metadata exactly once")
	}
}

func assertActionEventOrder(t *testing.T, events []string, expected ...string) {
	t.Helper()
	position := 0
	for _, event := range events {
		if position < len(expected) && event == expected[position] {
			position++
		}
	}
	if position != len(expected) {
		t.Fatalf("events %v do not contain ordered sequence %v", events, expected)
	}
}

const actionSyncKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: https://127.0.0.1:6443
    insecure-skip-tls-verify: true
contexts:
- name: context
  context:
    cluster: cluster
    user: user
    namespace: work
current-context: context
users:
- name: user
  user:
    token: fake
`
