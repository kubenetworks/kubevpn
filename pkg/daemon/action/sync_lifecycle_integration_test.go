package action

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

const actionSyncConnectionID = "sync-connection"

type actionSyncStore struct {
	mu            sync.Mutex
	state         lifecycle.State
	failUpdate    error
	failUpdateKey lifecycle.ResourceKey
	snapshotHook  func(lifecycle.State)
}

func (s *actionSyncStore) Snapshot() lifecycle.State {
	s.mu.Lock()
	state := s.state.Clone()
	hook := s.snapshotHook
	s.mu.Unlock()
	if hook != nil {
		hook(state)
	}
	return state
}

func (s *actionSyncStore) Update(fn func(*lifecycle.State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	if s.failUpdate != nil {
		before := s.state.Resources[s.failUpdateKey]
		after := next.Resources[s.failUpdateKey]
		if after != nil && (before == nil || before.Phase != after.Phase || before.Revision != after.Revision || !bytes.Equal(before.DomainRef.Payload, after.DomainRef.Payload)) {
			err := s.failUpdate
			s.failUpdate = nil
			return err
		}
	}
	if err := lifecycle.ValidateState(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

func (s *actionSyncStore) failNextDomainUpdate(key lifecycle.ResourceKey, err error) {
	s.mu.Lock()
	s.failUpdateKey = key
	s.failUpdate = err
	s.mu.Unlock()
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
	svr              *Server
	control          *handler.ConnectOptions
	manager          *lifecycle.Manager
	uids             map[string]string
	failures         map[string]bool
	routeFailures    map[string]bool
	deleteFailures   map[string]bool
	uniqueCloneNames bool
	cloneStarted     chan struct{}
	cloneRelease     chan struct{}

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
	env := &actionSyncEnv{control: control, uids: map[string]string{}, failures: map[string]bool{}, routeFailures: map[string]bool{}, deleteFailures: map[string]bool{}}
	hooks := resourceadapter.SyncHooks{
		EnsureClone: func(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			if env.cloneStarted != nil {
				select {
				case <-env.cloneStarted:
				default:
					close(env.cloneStarted)
				}
				<-env.cloneRelease
			}
			payload := actionSyncPayload(t, record)
			sourceName := payload.Source[strings.LastIndex(payload.Source, "/")+1:]
			target := "deployments/" + sourceName + "-sync-" + sourceName
			if env.uniqueCloneNames {
				target += "-" + payload.WorkloadNamespace
			}
			env.record("clone:" + payload.Source)
			env.record("worker:" + payload.Source)
			observation := lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: payload.WorkloadNamespace, Name: strings.TrimPrefix(target, "deployments/"), UID: "clone-" + payload.SourceUID, Path: target}, Health: lifecycle.HealthHealthy}
			if env.failures[payload.Source] {
				return observation, errors.New("injected clone failure")
			}
			return observation, nil
		},
		EnsureRoute: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			if env.cloneStarted != nil {
				select {
				case <-env.cloneStarted:
				default:
					close(env.cloneStarted)
				}
				<-env.cloneRelease
			}
			source := actionSyncPayload(t, record).Source
			env.record("route:" + source)
			if env.routeFailures[source] {
				return errors.New("injected route publication failure")
			}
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
			health := record.Health
			if record.Key.Kind == lifecycle.KindSyncClone && !record.ObjectRef.IsZero() {
				payload := actionSyncPayload(t, record)
				if env.failures[payload.Source] {
					health = lifecycle.HealthUnknown
				} else {
					health = lifecycle.HealthHealthy
				}
			}
			return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: health}, nil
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
		resolveSyncSource: func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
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
	return e.syncInNamespace("work", workloads...)
}

func (e *actionSyncEnv) syncInNamespace(namespace string, workloads ...string) error {
	return e.svr.Sync(&actionSyncServer{ctx: context.Background(), req: &rpc.SyncRequest{
		Namespace: namespace, Workloads: workloads, KubeconfigBytes: actionSyncKubeconfig,
		Headers: map[string]string{"x-user": "alice"}, LocalDir: "/local", RemoteDir: "/remote",
	}})
}

func (e *actionSyncEnv) unsync(workloads ...string) error {
	return e.svr.Unsync(&actionUnsyncServer{ctx: context.Background(), req: &rpc.UnsyncRequest{Workloads: workloads}})
}

func initSyncStatusControl(t *testing.T, control *handler.ConnectOptions) {
	t.Helper()
	configMap := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "manager", Name: config.ConfigMapPodTrafficManager, ResourceVersion: "1"},
		Data:       map[string]string{config.KeyEnvoy: "[]"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const collection = "/api/v1/namespaces/manager/configmaps"
		const item = collection + "/" + config.ConfigMapPodTrafficManager
		switch r.URL.Path {
		case collection:
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(&corev1.ConfigMapList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"},
				ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []corev1.ConfigMap{*configMap},
			})
		case item:
			_ = json.NewEncoder(w).Encode(configMap)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		// Stop the ConfigMap informer before disconnecting its httptest server.
		if err := control.Cleanup(context.Background()); err != nil {
			t.Errorf("stop ConfigMap informer during cleanup: %v", err)
		}
		server.CloseClientConnections()
		server.Close()
	})
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
contexts:
- name: context
  context:
    cluster: cluster
    namespace: work
current-context: context
`, server.URL)
	if err := control.InitClient(util.InitFactoryByBytes([]byte(kubeconfig), "work")); err != nil {
		t.Fatal(err)
	}
	control.ManagerNamespace = "manager"
	if err := control.EnsureConfigMapSynced(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSyncRPCStatusPreservesRequestedWorkload(t *testing.T) {
	const canonical = "deployments.apps/authors"
	for _, requested := range []string{"deploy/authors", canonical} {
		t.Run(requested, func(t *testing.T) {
			env := newActionSyncEnv(t)
			env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
				if source != requested && source != canonical {
					return "", "", fmt.Errorf("unexpected source %s", source)
				}
				return canonical, "uid-authors", nil
			}
			if err := env.sync(requested); err != nil {
				t.Fatal(err)
			}
			sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
			options := env.control.GetSyncSessions()[sessionID]
			if options == nil || !slices.Equal(options.Workloads, []string{canonical}) {
				t.Fatalf("runtime source is not canonical: %+v", options)
			}
			sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
			payload := actionSyncPayload(t, env.manager.Snapshot().Resources[sessionKey])
			if payload.Source != canonical || !slices.Equal(payload.Workloads, []string{requested}) {
				t.Fatalf("payload lost canonical or requested source: %+v", payload)
			}

			initSyncStatusControl(t, env.control)
			_, syncs, err := buildProxyAndSyncStatus(context.Background(), env.control)
			if err != nil {
				t.Fatal(err)
			}
			if len(syncs) != 1 || syncs[0].Workload != requested {
				t.Fatalf("status workload must preserve request %q: %+v", requested, syncs)
			}
			const clonePath = "deployments/authors-sync-authors"
			if options.TargetWorkloadNames[canonical] != clonePath {
				t.Fatalf("canonical clone target=%q, want %q", options.TargetWorkloadNames[canonical], clonePath)
			}
			if len(syncs[0].RuleList) != 1 || syncs[0].RuleList[0].DstWorkload != clonePath {
				t.Fatalf("canonical source/clone mapping changed: %+v", syncs[0].RuleList)
			}
			if requested != canonical {
				if err = env.sync(canonical); !errors.Is(err, lifecycle.ErrAlreadyExists) {
					t.Fatalf("canonical alias did not deduplicate the session: %v", err)
				}
				if err = env.unsync(requested); err != nil {
					t.Fatalf("unsync by requested alias: %v", err)
				}
			}
		})
	}
}

func TestSyncRetryKeepsPublishedAliasAfterStoreFailure(t *testing.T) {
	const original = "deploy/authors"
	const retryAlias = "deployment/authors"
	const canonical = "deployments.apps/authors"
	const clonePath = "deployments/authors-sync-authors"
	env := newActionSyncEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != original && source != retryAlias && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(original); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	options := env.control.GetSyncSessions()[sessionID]
	if options == nil || options.TargetWorkloadNames[canonical] != clonePath {
		t.Fatalf("published canonical clone target is wrong: %+v", options)
	}
	published := options.RequestWorkloads
	if !slices.Equal(published, []string{original}) {
		t.Fatalf("published display=%v, want %q", published, original)
	}
	publishedElement := &published[0]
	store := env.svr.resourceStore.(*actionSyncStore)
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[sessionKey].Phase = lifecycle.PhaseCleanupPending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	originalDomain := bytes.Clone(env.manager.Snapshot().Resources[sessionKey].DomainRef.Payload)
	store.failNextDomainUpdate(sessionKey, errors.New("injected DomainRef update failure"))
	if err := env.sync(retryAlias); err == nil || !strings.Contains(err.Error(), "injected DomainRef update failure") {
		t.Fatalf("retry did not expose injected Store failure: %v", err)
	}

	if current := options.RequestWorkloads; !slices.Equal(current, published) || &current[0] != publishedElement {
		t.Errorf("retry replaced published RequestWorkloads: before=%v after=%v", published, current)
	}
	if current := env.manager.Snapshot().Resources[sessionKey].DomainRef.Payload; !bytes.Equal(current, originalDomain) {
		t.Errorf("failed Store update changed DomainRef: before=%s after=%s", originalDomain, current)
	}
	initSyncStatusControl(t, env.control)
	statusWorkload := func() string {
		t.Helper()
		_, syncs, err := buildProxyAndSyncStatus(context.Background(), env.control)
		if err != nil {
			t.Fatal(err)
		}
		if len(syncs) != 1 {
			t.Fatalf("sync status entries=%d, want one", len(syncs))
		}
		return syncs[0].Workload
	}
	displayedAfterFailure := statusWorkload()
	if displayedAfterFailure != original {
		t.Errorf("failed retry changed status display to %q, want original %q", displayedAfterFailure, original)
	}
	selected, err := selectSyncSessions(env.manager.Snapshot(), actionSyncConnectionID, env.control.GetSyncSessions(), []string{displayedAfterFailure})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 {
		t.Errorf("displayed alias %q selected %d sessions after failed retry, want one", displayedAfterFailure, len(selected))
	}

	if err = env.sync(retryAlias); err != nil {
		t.Fatalf("successful alias retry: %v", err)
	}
	if current := options.RequestWorkloads; !slices.Equal(current, published) || &current[0] != publishedElement {
		t.Errorf("successful retry replaced published RequestWorkloads: before=%v after=%v", published, current)
	}
	payload := actionSyncPayload(t, env.manager.Snapshot().Resources[sessionKey])
	if payload.Source != canonical || !slices.Equal(payload.Workloads, []string{original}) {
		t.Errorf("successful retry changed published payload identity: %+v", payload)
	}
	displayedAfterSuccess := statusWorkload()
	if displayedAfterSuccess != original {
		t.Errorf("successful retry changed status display to %q, want original %q", displayedAfterSuccess, original)
	}
	if err = env.unsync(displayedAfterSuccess); err != nil {
		t.Fatalf("unsync by published alias: %v", err)
	}
	if options = env.control.GetSyncSessions()[sessionID]; options != nil {
		t.Errorf("published alias did not clean its session: %+v", options)
	}
}

func TestSyncRetryWithoutRuntimePublishesPreviousIdentityAtomically(t *testing.T) {
	const original = "deploy/authors"
	const retryAlias = "deployment/authors"
	const canonical = "deployments.apps/authors"
	env := newActionSyncEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != original && source != retryAlias && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(original); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	store := env.svr.resourceStore.(*actionSyncStore)
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[sessionKey].Phase = lifecycle.PhaseCleanupPending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	retained := env.control.GetSyncSessions()[sessionID]
	if retained == nil {
		t.Fatal("missing retained public metadata")
	}
	env.svr.removeSyncRuntime(sessionID)
	if env.svr.getSyncRuntime(sessionID) != nil {
		t.Fatal("failed to remove runtime for reconstruction test")
	}
	if err := env.sync(retryAlias); err != nil {
		t.Fatalf("retry without runtime: %v", err)
	}

	payload := actionSyncPayload(t, env.manager.Snapshot().Resources[sessionKey])
	if payload.Source != canonical || !slices.Equal(payload.Workloads, []string{original}) {
		t.Errorf("rebuilt runtime did not inherit previous payload identity: %+v", payload)
	}
	published := env.control.GetSyncSessions()[sessionID]
	if published == retained {
		t.Error("successful runtime rebuild retained the old public pointer")
	}
	if published == nil || env.svr.getSyncRuntime(sessionID).options != published {
		t.Error("runtime and public metadata were not atomically replaced by the same options")
	}
	if published != nil && !slices.Equal(published.RequestWorkloads, []string{original}) {
		t.Errorf("replacement display=%v, want original %q", published.RequestWorkloads, original)
	}
	if !slices.Equal(retained.RequestWorkloads, []string{original}) || !slices.Equal(retained.Workloads, []string{canonical}) {
		t.Errorf("retry mutated retained public options: %+v", retained)
	}
	initSyncStatusControl(t, env.control)
	_, syncs, err := buildProxyAndSyncStatus(context.Background(), env.control)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncs) != 1 || syncs[0].Workload != original {
		t.Errorf("rebuilt status lost previous alias: %+v", syncs)
	}
	if err = env.unsync(original); err != nil {
		t.Fatalf("unsync rebuilt session by previous alias: %v", err)
	}
	if env.control.GetSyncSessions()[sessionID] != nil {
		t.Error("previous alias did not clean rebuilt session")
	}
}

func TestSyncAcceptedAliasesCanUnsync(t *testing.T) {
	const original = "deploy/authors"
	const retryAlias = "deployment/authors"
	const canonical = "deployments.apps/authors"
	for _, cleanupAlias := range []string{original, retryAlias} {
		t.Run(cleanupAlias, func(t *testing.T) {
			env := newActionSyncEnv(t)
			env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
				if source != original && source != retryAlias && source != canonical {
					return "", "", fmt.Errorf("unexpected source %s", source)
				}
				return canonical, "uid-authors", nil
			}
			if err := env.sync(original); err != nil {
				t.Fatal(err)
			}
			sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
			sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
			store := env.svr.resourceStore.(*actionSyncStore)
			if err := store.Update(func(state *lifecycle.State) error {
				state.Resources[sessionKey].Phase = lifecycle.PhaseCleanupPending
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := env.sync(retryAlias); err != nil {
				t.Fatal(err)
			}
			if options := env.control.GetSyncSessions()[sessionID]; options == nil || !slices.Equal(options.RequestWorkloads, []string{original}) {
				t.Fatalf("retry changed published display: %+v", options)
			}
			if err := env.unsync("unknown-resource"); err != nil {
				t.Fatalf("unknown selector must remain a no-op: %v", err)
			}
			if env.control.GetSyncSessions()[sessionID] == nil {
				t.Fatal("unknown selector removed a session")
			}
			if err := env.unsync(cleanupAlias); err != nil {
				t.Fatalf("unsync by accepted alias %q: %v", cleanupAlias, err)
			}
			if env.control.GetSyncSessions()[sessionID] != nil {
				t.Errorf("accepted alias %q did not clean the session", cleanupAlias)
			}
		})
	}
}

func TestSyncRecoveryReusedMetadataPreservesRequestedAlias(t *testing.T) {
	const requested = "deploy/authors"
	const canonical = "deployments/authors"
	env := newSyncRecoveryEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(requested); err != nil {
		t.Fatal(err)
	}
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{
		ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: string(env.kubeconfig),
	})
	control := &handler.ConnectOptions{
		ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner", RequestRaw: raw,
	}
	if err := control.InitClient(util.InitFactoryByBytes(env.kubeconfig, "work")); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	// Model metadata restored before runtime reconstruction: Workloads exists,
	// but no request-display field has been initialized yet.
	reused := syncOptionsFromRecord(&syncRecord{WorkloadNamespace: "work", Workloads: []string{requested}})
	control.SetSyncSession(sessionID, reused)
	next := env.newServer(control)
	if err := next.restoreSyncRuntimes(context.Background()); err != nil {
		t.Fatal(err)
	}
	env.svr = next
	env.control = control
	published := control.GetSyncSessions()[sessionID]
	if published == reused {
		t.Fatal("recovery mutated the already published options in place")
	}
	if !slices.Equal(reused.Workloads, []string{requested}) || reused.RequestWorkloads != nil {
		t.Fatalf("recovery mutated retained public metadata: %+v", reused)
	}
	if published == nil || !slices.Equal(published.Workloads, []string{canonical}) {
		t.Fatalf("replacement runtime source is not canonical: %+v", published)
	}
	initSyncStatusControl(t, control)
	_, syncs, err := buildProxyAndSyncStatus(context.Background(), control)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncs) != 1 || syncs[0].Workload != requested {
		t.Fatalf("reused metadata recovery lost requested alias %q: %+v", requested, syncs)
	}
	if err = env.unsync(requested); err != nil {
		t.Fatalf("reused metadata unsync by requested alias: %v", err)
	}
}

func TestSyncRecoverySkipsSessionDeletedAfterStaleSnapshot(t *testing.T) {
	const requested = "deploy/authors"
	const canonical = "deployments/authors"
	env := newSyncRecoveryEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(requested); err != nil {
		t.Fatal(err)
	}
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{
		ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: string(env.kubeconfig),
	})
	control := &handler.ConnectOptions{
		ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner", RequestRaw: raw,
	}
	if err := control.InitClient(util.InitFactoryByBytes(env.kubeconfig, "work")); err != nil {
		t.Fatal(err)
	}
	next := env.newServer(control)
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	recoveryRead := make(chan struct{})
	allowRecovery := make(chan struct{})
	var blockFirstRead atomic.Bool
	blockFirstRead.Store(true)
	env.store.snapshotHook = func(lifecycle.State) {
		if blockFirstRead.CompareAndSwap(true, false) {
			close(recoveryRead)
			<-allowRecovery
		}
	}
	done := make(chan error, 1)
	go func() { done <- next.restoreSyncRuntimes(context.Background()) }()
	select {
	case <-recoveryRead:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery did not take its initial Active snapshot")
	}
	if err := env.unsync(requested); err != nil {
		t.Fatalf("delete while recovery held the stale snapshot: %v", err)
	}
	close(allowRecovery)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recovery did not finish after deletion")
	}
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	if got := env.manager.Snapshot().Resources[sessionKey].Phase; got != lifecycle.PhaseRemoved {
		t.Errorf("deleted session phase=%s, want Removed", got)
	}
	if next.getSyncRuntime(sessionID) != nil || control.GetSyncSessions()[sessionID] != nil {
		t.Error("recovery resurrected a session deleted after its stale snapshot")
	}
}

func TestSyncUnsyncSerializesPublicationAndDeletion(t *testing.T) {
	const requested = "deploy/authors"
	const canonical = "deployments.apps/authors"
	env := newActionSyncEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(requested); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	store := env.svr.resourceStore.(*actionSyncStore)
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[sessionKey].Phase = lifecycle.PhaseCleanupPending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.cloneStarted = make(chan struct{})
	env.cloneRelease = make(chan struct{})
	syncDone := make(chan error, 1)
	go func() { syncDone <- env.sync(requested) }()
	select {
	case <-env.cloneStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Sync did not block inside EnsureGraph")
	}
	postGraph := make(chan struct{})
	allowPublish := make(chan struct{})
	var blockPostGraph atomic.Bool
	blockPostGraph.Store(true)
	store.snapshotHook = func(state lifecycle.State) {
		if state.Resources[sessionKey].Phase == lifecycle.PhaseActive && blockPostGraph.CompareAndSwap(true, false) {
			close(postGraph)
			<-allowPublish
		}
	}
	close(env.cloneRelease)
	select {
	case <-postGraph:
	case <-time.After(2 * time.Second):
		t.Fatal("Sync did not reach the post-EnsureGraph publication barrier")
	}
	unsyncDone := make(chan error, 1)
	go func() { unsyncDone <- env.unsync(requested) }()
	// Without session admission, Unsync can delete after EnsureGraph but before
	// SetSyncSession. With admission it must wait for the complete Sync publish.
	deadline := time.Now().Add(100 * time.Millisecond)
	for !slices.Contains(env.Events(), "leave:"+canonical) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(allowPublish)
	if err := <-syncDone; err != nil {
		t.Errorf("Sync failed during publication/delete serialization: %v", err)
	}
	if err := <-unsyncDone; err != nil {
		t.Errorf("Unsync failed during publication/delete serialization: %v", err)
	}
	if got := env.manager.Snapshot().Resources[sessionKey].Phase; got != lifecycle.PhaseRemoved {
		t.Errorf("session phase after serialized Sync/Unsync=%s, want Removed", got)
	}
	if env.control.GetSyncSessions()[sessionID] != nil || env.svr.getSyncRuntime(sessionID) != nil {
		t.Error("Store/public/runtime state diverged after serialized Sync/Unsync")
	}
}

func TestUnsyncCanonicalizesWithinCandidateNamespace(t *testing.T) {
	const original = "deploy/authors"
	const retryAlias = "deployment/authors"
	const canonical = "deployments.apps/authors"
	env := newActionSyncEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, namespace string, source string) (string, string, error) {
		if source == "deployments.apps/other" {
			return source, "uid-other", nil
		}
		if source != original && source != retryAlias && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		if namespace == "work" {
			return "", "", errors.New("connection namespace lookup failed")
		}
		if namespace != "session-ns" {
			return "", "", fmt.Errorf("unexpected namespace %s", namespace)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.syncInNamespace("work", "deployments.apps/other"); err != nil {
		t.Fatal(err)
	}
	if err := env.syncInNamespace("session-ns", original); err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "session-ns", canonical)
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	store := env.svr.resourceStore.(*actionSyncStore)
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[sessionKey].Phase = lifecycle.PhaseCleanupPending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.syncInNamespace("session-ns", retryAlias); err != nil {
		t.Fatal(err)
	}
	if err := env.unsync(retryAlias); err != nil {
		t.Fatalf("unsync retry alias through session namespace: %v", err)
	}
	if env.control.GetSyncSessions()[sessionID] != nil {
		t.Error("retry alias did not clean the session in its own namespace")
	}
	otherID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments.apps/other")
	if env.control.GetSyncSessions()[otherID] == nil {
		t.Error("canonical unsync deleted a session from the connection namespace")
	}
}

func TestSyncRecoveryWaitsForSyncAdmission(t *testing.T) {
	const requested = "deploy/authors"
	const canonical = "deployments/authors"
	env := newSyncRecoveryEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(requested); err != nil {
		t.Fatal(err)
	}
	raw := mustMarshalConnectRequest(&rpc.ConnectRequest{
		ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: string(env.kubeconfig),
	})
	control := &handler.ConnectOptions{
		ConnectionID: actionSyncConnectionID, ManagerNamespace: "manager", WorkloadNamespace: "work", OwnerID: "owner", RequestRaw: raw,
	}
	if err := control.InitClient(util.InitFactoryByBytes(env.kubeconfig, "work")); err != nil {
		t.Fatal(err)
	}
	next := env.newServer(control)
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	unlock := next.lockSyncAdmission(sessionID)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(unlock) }
	defer release()
	done := make(chan error, 1)
	go func() { done <- next.restoreSyncRuntimes(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("recovery published while sync admission was held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if next.getSyncRuntime(sessionID) != nil {
		t.Fatal("recovery published runtime before admission was released")
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recovery did not finish after admission was released")
	}
}

func TestSyncRecoveryStatusPreservesRequestedAlias(t *testing.T) {
	const requested = "deploy/authors"
	const canonical = "deployments/authors"
	env := newSyncRecoveryEnv(t)
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, _ string, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		return canonical, "uid-authors", nil
	}
	if err := env.sync(requested); err != nil {
		t.Fatal(err)
	}
	env.restartWithoutSyncthing()
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", canonical)
	options := env.control.GetSyncSessions()[sessionID]
	if options == nil || !slices.Equal(options.Workloads, []string{canonical}) {
		t.Fatalf("recovered runtime source is not canonical: %+v", options)
	}
	initSyncStatusControl(t, env.control)
	_, syncs, err := buildProxyAndSyncStatus(context.Background(), env.control)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncs) != 1 || syncs[0].Workload != requested {
		t.Fatalf("recovered status lost requested alias %q: %+v", requested, syncs)
	}
	if err = env.unsync(requested); err != nil {
		t.Fatalf("recovered unsync by requested alias: %v", err)
	}
}

func TestSyncRPCMultipleSourcesDuplicateAndSelectiveUnsync(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	if got := len(env.control.GetSyncSessions()); got != 2 {
		t.Fatalf("sessions=%d", got)
	}
	sessionAID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")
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
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/b")] == nil {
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
		record := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID(actionSyncConnectionID, "work", source)}]
		if record == nil || record.Phase != want {
			t.Fatalf("%s record=%+v, want %s", source, record, want)
		}
	}
	cloneB := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: lifecycle.StableID(actionSyncConnectionID, "work", "deployments/b")}]
	if cloneB == nil || cloneB.ObjectRef.IsZero() || cloneB.Phase != lifecycle.PhaseCleanupPending {
		t.Fatalf("B clone cleanup state=%+v", cloneB)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] == nil {
		t.Fatal("B failure removed A runtime metadata")
	}
}

func TestSyncRPCRouteFailureRetryReusesCloneAndRuntime(t *testing.T) {
	env := newActionSyncEnv(t)
	env.routeFailures["deployments/a"] = true
	if err := env.sync("deployments/a"); err == nil || !strings.Contains(err.Error(), "injected route publication failure") {
		t.Fatalf("route publication failure=%v", err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	before := env.manager.Snapshot().Resources[cloneKey].ObjectRef
	runtime := env.svr.getSyncRuntime(sessionID)
	if runtime == nil || before.IsZero() {
		t.Fatalf("partial runtime=%p clone=%+v", runtime, before)
	}
	env.routeFailures["deployments/a"] = false
	if err := env.sync("deployments/a"); err != nil {
		t.Fatalf("retry route publication: %v", err)
	}
	if got := env.svr.getSyncRuntime(sessionID); got != runtime {
		t.Fatalf("retry replaced runtime %p with %p", runtime, got)
	}
	if got := env.manager.Snapshot().Resources[cloneKey].ObjectRef; got != before {
		t.Fatalf("retry changed clone reference from %+v to %+v", before, got)
	}
	if got := env.eventCount("clone:deployments/a"); got != 1 {
		t.Fatalf("retry created %d clones", got)
	}
	if got := env.eventCount("worker:deployments/a"); got != 1 {
		t.Fatalf("retry created %d worker sets", got)
	}
}

func TestSyncRPCPartialCloneRetryAdoptsExistingReference(t *testing.T) {
	env := newActionSyncEnv(t)
	env.failures["deployments/a"] = true
	if err := env.sync("deployments/a"); err == nil || !strings.Contains(err.Error(), "injected clone failure") {
		t.Fatalf("clone readiness failure=%v", err)
	}
	sessionID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	before := env.manager.Snapshot().Resources[cloneKey].ObjectRef
	runtime := env.svr.getSyncRuntime(sessionID)
	if runtime == nil || before.IsZero() {
		t.Fatalf("partial runtime=%p clone=%+v", runtime, before)
	}
	env.failures["deployments/a"] = false
	if err := env.sync("deployments/a"); err != nil {
		t.Fatalf("retry partial clone: %v", err)
	}
	if got := env.svr.getSyncRuntime(sessionID); got != runtime {
		t.Fatalf("retry replaced runtime %p with %p", runtime, got)
	}
	if got := env.manager.Snapshot().Resources[cloneKey].ObjectRef; got != before {
		t.Fatalf("retry changed clone reference from %+v to %+v", before, got)
	}
	if got := env.eventCount("clone:deployments/a"); got != 1 {
		t.Fatalf("readiness retry created %d clones", got)
	}
	if got := env.eventCount("worker:deployments/a"); got != 1 {
		t.Fatalf("readiness retry created %d worker sets", got)
	}
}

func TestEnsureSyncCloneObservesTransientUIDAndReadinessBeforeAdoption(t *testing.T) {
	var cloneUID string
	postCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIVersions{Versions: []string{"v1"}})
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "v1"})
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
	})
	mux.HandleFunc("/apis/apps/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/work/deployments/a-sync-a", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			postCalls++
			http.Error(w, "unexpected mutation", http.StatusMethodNotAllowed)
			return
		}
		writeActionSyncJSON(w, &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{
			Namespace: "work", Name: "a-sync-a", UID: types.UID(cloneUID), Labels: map[string]string{
				config.ManageBy: config.ConfigMapPodTrafficManager,
				"owner-ref":     "a-sync-a", "origin-workload": "a", "source-only": "must-not-be-selected",
			},
		}})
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
	options := &handler.SyncOptions{WorkloadNamespace: "work", Workloads: []string{"deployments/a"}, TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync-a"}}
	if err := options.InitClient(util.InitFactoryByBytes([]byte(kubeconfig), "work")); err != nil {
		t.Fatal(err)
	}
	waitCalls := 0
	observedSelector := ""
	runtime := &syncRuntime{options: options, waitReady: func(_ context.Context, selector string) error {
		waitCalls++
		observedSelector = selector
		if waitCalls == 1 {
			return errors.New("readiness temporarily unavailable")
		}
		return nil
	}}
	svr := &Server{}
	svr.setSyncRuntime("session-a", runtime)
	payload := lifecyclestore.SyncPayload{SessionID: "session-a", Source: "deployments/a", WorkloadNamespace: "work"}
	raw, _ := json.Marshal(payload)
	ref := lifecycle.ObjectRef{Namespace: "work", Name: "a-sync-a", Path: "deployments/a-sync-a"}
	record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: "session-a"}, ObjectRef: ref, DomainRef: lifecycle.DomainRef{Payload: raw}}

	cloneUID = ""
	observation, err := svr.ensureSyncClone(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "sync clone UID is empty") {
		t.Fatalf("empty UID observation=%+v err=%v", observation, err)
	}
	if observation.ObjectRef != ref || waitCalls != 0 {
		t.Fatalf("empty UID did not retain reference or avoid readiness wait: %+v calls=%d", observation, waitCalls)
	}
	cloneUID = "clone-uid"
	observation, err = svr.ensureSyncClone(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "readiness temporarily unavailable") {
		t.Fatalf("readiness observation=%+v err=%v", observation, err)
	}
	if observation.ObjectRef.UID != "clone-uid" || observation.ObjectRef.Path != ref.Path {
		t.Fatalf("transient readiness failure lost observed reference: %+v", observation)
	}
	observation, err = svr.ensureSyncClone(context.Background(), record)
	if err != nil {
		t.Fatalf("ready adoption retry: %v", err)
	}
	if observation.Health != lifecycle.HealthHealthy || observation.ObjectRef.UID != "clone-uid" || !runtime.cloneReady {
		t.Fatalf("adoption observation=%+v runtime=%+v", observation, runtime)
	}
	expectedSelector := labels.SelectorFromSet(map[string]string{
		config.ManageBy: config.ConfigMapPodTrafficManager,
		"owner-ref":     "a-sync-a", "origin-workload": "a",
	}).String()
	parsedSelector, err := labels.Parse(observedSelector)
	if err != nil {
		t.Fatalf("parse observation selector %q: %v", observedSelector, err)
	}
	if parsedSelector.String() != expectedSelector {
		t.Fatalf("observation selector=%q, want generated pod labels only %q", observedSelector, expectedSelector)
	}
	if postCalls != 0 || waitCalls != 2 {
		t.Fatalf("adoption created/mutated clone or skipped retries: mutations=%d waits=%d", postCalls, waitCalls)
	}
}

func (e *actionSyncEnv) eventCount(expected string) int {
	count := 0
	for _, event := range e.Events() {
		if event == expected {
			count++
		}
	}
	return count
}

func TestSyncRPCResolvesSourceInRequestNamespace(t *testing.T) {
	env := newActionSyncEnv(t)
	env.control.WorkloadNamespace = "retained-namespace"
	resolve := env.svr.resolveSyncSource
	var resolvedNamespace string
	env.svr.resolveSyncSource = func(ctx context.Context, control *handler.ConnectOptions, namespace, source string) (string, string, error) {
		resolvedNamespace = namespace
		return resolve(ctx, control, namespace, source)
	}
	if err := env.syncInNamespace("request-namespace", "deployments/a"); err != nil {
		t.Fatal(err)
	}
	if resolvedNamespace != "request-namespace" {
		t.Fatalf("resolved namespace=%q, want request namespace", resolvedNamespace)
	}
	options := env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "request-namespace", "deployments/a")]
	if options == nil || options.WorkloadNamespace != "request-namespace" {
		t.Fatalf("sync options retained the wrong namespace: %+v", options)
	}
}

func TestResolveSyncSourceUsesExplicitNamespaceFactory(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIVersions{Versions: []string{"v1"}})
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "v1"})
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
	})
	mux.HandleFunc("/apis/apps/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/request-namespace/deployments/a", func(w http.ResponseWriter, _ *http.Request) {
		writeActionSyncJSON(w, &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{Namespace: "request-namespace", Name: "a", UID: "source-uid"}})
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
    namespace: retained-namespace
current-context: context
`
	control := &handler.ConnectOptions{WorkloadNamespace: "retained-namespace"}
	if err := control.InitClient(util.InitFactoryByBytes([]byte(kubeconfig), "retained-namespace")); err != nil {
		t.Fatal(err)
	}
	canonical, uid, err := resolveSyncSource(context.Background(), control, "request-namespace", "deployments/a")
	if err != nil {
		t.Fatal(err)
	}
	if canonical != "deployments.apps/a" || uid != "source-uid" {
		t.Fatalf("resolved source=%s uid=%s", canonical, uid)
	}
}

func writeActionSyncJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func TestUnsyncRPCAcceptsOriginalSourceAlias(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployment/a"); err != nil {
		t.Fatal(err)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] == nil {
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
	sessionAID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")
	sessionBID := lifecycle.StableID(actionSyncConnectionID, "work", "deployments/b")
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
