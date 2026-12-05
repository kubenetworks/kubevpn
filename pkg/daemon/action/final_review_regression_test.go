package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

func TestFinalReviewDisconnectRejectsIncompleteRuntimeGraph(t *testing.T) {
	for _, missing := range []lifecycle.Kind{
		lifecycle.KindConnection,
		lifecycle.KindDataPlane,
		lifecycle.KindSyncSession,
		lifecycle.KindSyncRoute,
		lifecycle.KindSyncClone,
	} {
		t.Run(string(missing), func(t *testing.T) {
			env := newConnectedSyncEnv(t, "conn-incomplete-disconnect")
			removeFinalReviewRecord(t, env, missing)

			err := env.Disconnect("conn-incomplete-disconnect")
			assertFinalReviewIncompleteGraphPreserved(t, env, "conn-incomplete-disconnect", err)
		})
	}
}

func TestFinalReviewUninstallRejectsIncompleteRuntimeGraph(t *testing.T) {
	for _, missing := range []lifecycle.Kind{
		lifecycle.KindConnection,
		lifecycle.KindDataPlane,
		lifecycle.KindSyncSession,
		lifecycle.KindSyncRoute,
		lifecycle.KindSyncClone,
	} {
		t.Run(string(missing), func(t *testing.T) {
			env := newConnectedSyncEnv(t, "conn-incomplete-uninstall")
			removeFinalReviewRecord(t, env, missing)

			err := env.svr.uninstall(context.Background(), "conn-incomplete-uninstall", nil, "manager", nil)
			assertFinalReviewIncompleteGraphPreserved(t, env, "conn-incomplete-uninstall", err)
		})
	}
}

func removeFinalReviewRecord(t *testing.T, env *disconnectGraphEnv, kind lifecycle.Kind) {
	t.Helper()
	connectionID := env.control.GetConnectionID()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: env.sessionID}
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: env.sessionID}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: env.sessionID}
	if err := env.store.Update(func(state *lifecycle.State) error {
		switch kind {
		case lifecycle.KindConnection:
			for key, record := range state.Resources {
				if key != env.managerKey && record.Owner != nil {
					delete(state.Resources, key)
				}
			}
			delete(state.Resources, connectionKey)
		case lifecycle.KindDataPlane:
			delete(state.Resources, dataPlaneKey)
			for _, record := range state.Resources {
				record.Requires = removeFinalReviewDependency(record.Requires, dataPlaneKey)
			}
		case lifecycle.KindSyncSession:
			delete(state.Resources, sessionKey)
			delete(state.Resources, cloneKey)
			delete(state.Resources, routeKey)
		case lifecycle.KindSyncRoute:
			delete(state.Resources, routeKey)
		case lifecycle.KindSyncClone:
			delete(state.Resources, cloneKey)
			state.Resources[routeKey].Requires = removeFinalReviewDependency(state.Resources[routeKey].Requires, cloneKey)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func removeFinalReviewDependency(dependencies []lifecycle.ResourceKey, unwanted lifecycle.ResourceKey) []lifecycle.ResourceKey {
	result := dependencies[:0]
	for _, dependency := range dependencies {
		if dependency != unwanted {
			result = append(result, dependency)
		}
	}
	return result
}

func assertFinalReviewIncompleteGraphPreserved(t *testing.T, env *disconnectGraphEnv, connectionID string, err error) {
	t.Helper()
	if !errors.Is(err, config.ErrCleanupFailed) {
		t.Fatalf("cleanup error = %v, want CleanupFailed", err)
	}
	if !env.ConnectionExists(connectionID) {
		t.Fatal("incomplete graph discarded the runtime connection")
	}
	if env.control.GetSyncSessions()[env.sessionID] == nil || env.svr.getSyncRuntime(env.sessionID) == nil {
		t.Fatal("incomplete graph discarded sync retry ownership")
	}
	for _, event := range []string{"leave-proxy", "leave-sync-route", "delete-sync-clone", "disconnect-data-plane", "cleanup-control"} {
		env.AssertNotEvent(event)
	}
}

type finalReviewRootPeer struct {
	rpc.UnimplementedDaemonServer
}

func (*finalReviewRootPeer) Disconnect(stream rpc.Daemon_DisconnectServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&rpc.DisconnectResponse{Message: "root disconnected"})
}

func finalReviewRootClient(t *testing.T) rpc.DaemonClient {
	t.Helper()
	return recoveryGRPCClient(t, &finalReviewRootPeer{})
}

type finalReviewRouteCall struct {
	CIDR   string
	Type   rpc.RouteType
	Device string
}

type finalReviewRouteClient struct {
	rpc.DaemonClient
	mu             sync.Mutex
	calls          []finalReviewRouteCall
	statusResponse *rpc.StatusResponse
}

func (c *finalReviewRouteClient) Route(_ context.Context, req *rpc.RouteRequest, _ ...grpc.CallOption) (*rpc.RouteResponse, error) {
	c.mu.Lock()
	c.calls = append(c.calls, finalReviewRouteCall{CIDR: req.GetCidr(), Type: req.GetType(), Device: req.GetDev()})
	c.mu.Unlock()
	return &rpc.RouteResponse{}, nil
}

func (c *finalReviewRouteClient) Status(context.Context, *rpc.StatusRequest, ...grpc.CallOption) (*rpc.StatusResponse, error) {
	if c.statusResponse != nil {
		return c.statusResponse, nil
	}
	return &rpc.StatusResponse{List: []*rpc.Status{{ConnectionID: "route-connection", IPv4: "127.0.0.1", Status: StatusOk}}}, nil
}

func (c *finalReviewRouteClient) requests() []finalReviewRouteCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]finalReviewRouteCall(nil), c.calls...)
}

func newFinalReviewRouteServer(store lifecycle.Store, client rpc.DaemonClient) (*Server, *handler.ConnectOptions) {
	connectionID := "route-connection"
	control := &handler.ConnectOptions{ConnectionID: connectionID, ManagerNamespace: "manager", WorkloadNamespace: "work"}
	svr := &Server{
		resourceStore: store,
		registry:      connectionRegistry{list: []handler.Connection{control}, currentID: connectionID},
		sudoHealth:    map[string]tunIP{connectionID: {v4: "127.0.0.1", status: StatusOk}},
		GetClient:     func(bool) (rpc.DaemonClient, error) { return client, nil },
	}
	svr.resources = lifecycle.NewManager(store, svr.lifecycleAdapters())
	return svr, control
}

func TestFinalReviewSyncFreeMissingConnectionDisconnectUsesCompleteFallback(t *testing.T) {
	for _, removed := range []bool{false, true} {
		name := "missing"
		if removed {
			name = "removed"
		}
		t.Run(name, func(t *testing.T) {
			env := newConnectedSyncEnv(t, "conn-sync-free-fallback")
			removeFinalReviewSyncRuntime(env)
			removeFinalReviewConnectionGraph(t, env, removed)
			control := &finalReviewLeaveControl{ConnectOptions: env.control, onLeave: func() { env.record("leave-proxy") }}
			env.svr.registry.removeInstance(env.control)
			env.svr.registry.add(control, false)
			if err := env.Disconnect("conn-sync-free-fallback"); err != nil {
				t.Fatal(err)
			}
			env.AssertEvents("leave-proxy", "disconnect-data-plane", "cleanup-control")
			env.AssertBefore("leave-proxy", "disconnect-data-plane")
			env.AssertBefore("disconnect-data-plane", "cleanup-control")
			if env.ConnectionExists("conn-sync-free-fallback") {
				t.Fatal("successful fallback left the control runtime")
			}
		})
	}
}

func TestFinalReviewSyncFreeMissingConnectionProxyFailureUsesCompleteFallback(t *testing.T) {
	for _, removed := range []bool{false, true} {
		name := "missing"
		if removed {
			name = "removed"
		}
		t.Run(name, func(t *testing.T) {
			env := newProductionAdmissionEnv(t)
			defer env.rootRPC.Close()
			ctx := context.Background()
			connectionID := env.connect(ctx, "work-a", "manager-a")
			env.manager.injectStarted = make(chan struct{})
			env.manager.injectRelease = make(chan struct{})
			env.manager.setInjectError(errors.New("injected production Proxy failure"))
			proxyDone := make(chan error, 1)
			go func() {
				_, proxyErr := env.proxyError(ctx, "work-a", "manager-a", "fallback")
				proxyDone <- proxyErr
			}()
			<-env.manager.injectStarted
			if err := env.store.Update(func(state *lifecycle.State) error {
				connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
				for key, record := range state.Resources {
					if record.Owner != nil && *record.Owner == connectionKey {
						delete(state.Resources, key)
					}
				}
				if removed {
					state.Resources[connectionKey].Phase = lifecycle.PhaseRemoved
				} else {
					delete(state.Resources, connectionKey)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			close(env.manager.injectRelease)
			err := <-proxyDone
			if err == nil {
				t.Fatal("missing Proxy graph failure was not returned")
			}
			env.manager.mu.Lock()
			leaveCalls := env.manager.leaveCalls
			env.manager.mu.Unlock()
			if leaveCalls != 2 {
				t.Fatalf("Proxy failure fallback leave calls = %d, want dependent leave plus idempotent control cleanup", leaveCalls)
			}
			if current, _ := env.svr.registry.find(connectionID); current != nil {
				t.Fatal("successful Proxy fallback left control runtime")
			}
			if current, _ := env.root.registry.find(connectionID); current != nil {
				t.Fatal("successful Proxy fallback left root runtime")
			}
		})
	}
}

type finalReviewLeaveControl struct {
	*handler.ConnectOptions
	leaveErr error
	onLeave  func()
}

func (c *finalReviewLeaveControl) LeaveAllProxyResources(context.Context) error {
	if c.onLeave != nil {
		c.onLeave()
	}
	return c.leaveErr
}

func prepareFinalReviewFallbackFailure(t *testing.T, leaveErr error) (*disconnectGraphEnv, *finalReviewLeaveControl) {
	t.Helper()
	env := newConnectedSyncEnv(t, "conn-fallback-order")
	removeFinalReviewSyncRuntime(env)
	removeFinalReviewConnectionGraph(t, env, false)
	control := &finalReviewLeaveControl{ConnectOptions: env.control, leaveErr: leaveErr, onLeave: func() { env.record("leave-proxy") }}
	env.svr.registry.removeInstance(env.control)
	env.svr.registry.add(control, false)
	return env, control
}

func TestFinalReviewFallbackStopsAfterFailedDependent(t *testing.T) {
	leaveErr := errors.New("proxy leave failed")
	env, _ := prepareFinalReviewFallbackFailure(t, leaveErr)
	err := env.Disconnect("conn-fallback-order")
	if !errors.Is(err, leaveErr) {
		t.Fatalf("fallback error = %v, want proxy leave cause", err)
	}
	env.AssertNotEvent("disconnect-data-plane")
	env.AssertNotEvent("cleanup-control")
	if !env.ConnectionExists("conn-fallback-order") {
		t.Fatal("proxy leave failure discarded runtime retry state")
	}
}

func TestFinalReviewFallbackSkipsControlCleanupAfterRootFailure(t *testing.T) {
	env, _ := prepareFinalReviewFallbackFailure(t, nil)
	rootErr := errors.New("root client unavailable")
	env.svr.GetClient = func(bool) (rpc.DaemonClient, error) { return nil, rootErr }
	err := env.Disconnect("conn-fallback-order")
	if !errors.Is(err, rootErr) {
		t.Fatalf("fallback error = %v, want root cause", err)
	}
	env.AssertEvents("leave-proxy")
	env.AssertNotEvent("cleanup-control")
	if !env.ConnectionExists("conn-fallback-order") {
		t.Fatal("root failure discarded runtime retry state")
	}
}

func TestFinalReviewFallbackRejectsMissingRootClient(t *testing.T) {
	env, _ := prepareFinalReviewFallbackFailure(t, nil)
	env.svr.GetClient = nil
	err := env.Disconnect("conn-fallback-order")
	if err == nil || !strings.Contains(err.Error(), "root daemon client") {
		t.Fatalf("fallback error = %v, want missing root client", err)
	}
	env.AssertNotEvent("cleanup-control")
	if !env.ConnectionExists("conn-fallback-order") {
		t.Fatal("missing root client discarded runtime retry state")
	}
}

func removeFinalReviewSyncRuntime(env *disconnectGraphEnv) {
	env.control.RemoveSyncSession(env.sessionID)
	env.svr.removeSyncRuntime(env.sessionID)
}

func removeFinalReviewConnectionGraph(t *testing.T, env *disconnectGraphEnv, removed bool) {
	t.Helper()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: env.control.GetConnectionID()}
	if err := env.store.Update(func(state *lifecycle.State) error {
		for key, record := range state.Resources {
			if record.Owner != nil && *record.Owner == connectionKey {
				delete(state.Resources, key)
			}
		}
		for key := range state.Resources {
			if key.Kind == lifecycle.KindSyncSession || key.Kind == lifecycle.KindSyncRoute || key.Kind == lifecycle.KindSyncClone {
				delete(state.Resources, key)
			}
		}
		if removed {
			state.Resources[connectionKey].Phase = lifecycle.PhaseRemoved
		} else {
			delete(state.Resources, connectionKey)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFinalReviewUnsyncClassifiesPartialCleanup(t *testing.T) {
	env := newActionSyncEnv(t)
	if err := env.sync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	env.deleteFailures["deployments/a"] = true
	err := env.unsync("deployments/a")
	if !errors.Is(err, config.ErrCleanupFailed) || !strings.Contains(err.Error(), "injected route deletion failure") {
		t.Fatalf("Unsync error = %v, want CleanupFailed and original cause", err)
	}
	if got := exitcode.FromError(err); got != exitcode.CleanupFailed {
		t.Fatalf("Unsync exit code = %d, want %d", got, exitcode.CleanupFailed)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(actionSyncConnectionID, "work", "deployments/a")] == nil {
		t.Fatal("failed Unsync discarded retry ownership")
	}
}

func TestFinalReviewColdStatusSharesSingleRootProbe(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	env.connect(ctx, "work-a", "manager-a")
	env.connect(ctx, "work-b", "manager-b")
	env.svr.healthMu.Lock()
	env.svr.sudoHealth = nil
	env.svr.healthMu.Unlock()
	before := env.rootTransport.statusCalls.Load()
	status, err := env.userClient.Status(ctx, &rpc.StatusRequest{})
	if err != nil || len(status.GetList()) != 2 {
		t.Fatalf("cold two-connection Status = %+v, %v", status, err)
	}
	if got := env.rootTransport.statusCalls.Load() - before; got != 1 {
		t.Fatalf("cold two-connection Status performed %d root probes, want one", got)
	}
}

func TestFinalReviewOnlineQueriesIncludeStoreOnlyConnections(t *testing.T) {
	for _, phase := range []lifecycle.Phase{lifecycle.PhaseCleanupPending, lifecycle.PhaseActive} {
		t.Run(string(phase), func(t *testing.T) {
			store := &actionSyncStore{state: lifecycle.NewState()}
			key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "store-only"}
			lastError := "replay failed: retained cleanup cause"
			if err := store.Update(func(state *lifecycle.State) error {
				state.CurrentConnectionID = key.ID
				state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Scope: lifecycle.ScopeDaemon, Phase: phase, Health: lifecycle.HealthUnhealthy, LastError: lastError}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			svr := &Server{resourceStore: store, resources: lifecycle.NewManager(store, nil), sudoHealth: map[string]tunIP{}}
			status, err := svr.Status(context.Background(), &rpc.StatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(status.GetList()) != 1 {
				t.Fatalf("Store-only Status list = %+v", status.GetList())
			}
			entry := status.GetList()[0]
			if entry.GetConnectionID() != key.ID || entry.GetLifecyclePhase() != string(phase) || entry.GetHealth() != string(lifecycle.HealthUnhealthy) || entry.GetLastError() != lastError {
				t.Fatalf("Store-only Status entry = %+v", entry)
			}
			list, err := svr.ConnectionList(context.Background(), &rpc.ConnectionListRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(list.GetList()) != 1 || list.GetList()[0].GetLastError() != lastError || list.GetCurrentConnectionID() != key.ID {
				t.Fatalf("Store-only ConnectionList = %+v", list)
			}
		})
	}
}

func TestFinalReviewRouteAddRestartAndDeleteUseCanonicalRecords(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "route-connection"}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionKey.ID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client := &finalReviewRouteClient{}
	svr, _ := newFinalReviewRouteServer(store, client)
	ctx := context.Background()
	if _, err := svr.Route(ctx, &rpc.RouteRequest{Cidr: "192.0.2.0/24", Type: rpc.RouteType_ROUTE_ADD}); err != nil {
		t.Fatal(err)
	}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: lifecycle.StableID(connectionKey.ID, "192.0.2.0/24")}
	record := store.Snapshot().Resources[routeKey]
	if record == nil || record.Phase != lifecycle.PhaseActive || record.RecoveryPolicy != lifecycle.Recreate {
		t.Fatalf("dynamic route was not canonically persisted: %+v", record)
	}

	restarted, _ := newFinalReviewRouteServer(store, client)
	_ = restarted.resources.Recover(ctx)
	requests := client.requests()
	if len(requests) != 2 || requests[1].Type != rpc.RouteType_ROUTE_ADD || requests[1].CIDR != "192.0.2.0/24" {
		t.Fatalf("route recovery requests = %+v, want exactly one replayed add", requests)
	}
	if _, err := restarted.Route(ctx, &rpc.RouteRequest{Cidr: "192.0.2.0/24", Type: rpc.RouteType_ROUTE_DELETE}); err != nil {
		t.Fatal(err)
	}
	requests = client.requests()
	if len(requests) != 3 || requests[2].Type != rpc.RouteType_ROUTE_DELETE {
		t.Fatalf("route delete requests = %+v", requests)
	}
	if got := store.Snapshot().Resources[routeKey]; got == nil || got.Phase != lifecycle.PhaseRemoved {
		t.Fatalf("deleted route record = %+v, want Removed", got)
	}
}

func TestFinalReviewRestoreAndReconcileRecoversRouteWithCurrentDevice(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	connectionID := env.connect(ctx, "work-a", "manager-a")
	rootClient := &finalReviewRouteClient{statusResponse: &rpc.StatusResponse{List: []*rpc.Status{{
		ConnectionID: connectionID, IPv4: "127.0.0.1", Status: StatusOk,
	}}}}
	originalGetClient := env.svr.GetClient
	env.svr.GetClient = func(isSudo bool) (rpc.DaemonClient, error) {
		if isSudo {
			return rootClient, nil
		}
		return originalGetClient(false)
	}
	if _, err := env.svr.Route(ctx, &rpc.RouteRequest{Cidr: "192.0.2.0/24", Type: rpc.RouteType_ROUTE_ADD}); err != nil {
		t.Fatal(err)
	}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: lifecycle.StableID(connectionID, "192.0.2.0/24")}
	if err := env.store.Update(func(state *lifecycle.State) error {
		record := state.Resources[routeKey]
		var payload lifecyclestore.RouteRulePayload
		if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
			return err
		}
		payload.Device = "stale-tun-name"
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		record.DomainRef.Payload = raw
		record.ObjectRef.Name = payload.Device
		record.Revision++
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Drive the real startup entry point; do not call Manager.Recover directly.
	env.svr.RestoreAndReconcile(ctx)
	requests := rootClient.requests()
	if len(requests) != 2 || requests[1].Type != rpc.RouteType_ROUTE_ADD {
		t.Fatalf("RestoreAndReconcile route requests = %+v, want replayed add", requests)
	}
	currentDevice := requests[0].Device
	if currentDevice == "stale-tun-name" || requests[1].Device != currentDevice {
		t.Fatalf("route replay device = %q, want current %q instead of stale name", requests[1].Device, currentDevice)
	}
	if _, err := env.svr.Route(ctx, &rpc.RouteRequest{Cidr: "192.0.2.0/24", Type: rpc.RouteType_ROUTE_DELETE}); err != nil {
		t.Fatal(err)
	}
	requests = rootClient.requests()
	if len(requests) != 3 || requests[2].Type != rpc.RouteType_ROUTE_DELETE || requests[2].Device != currentDevice {
		t.Fatalf("route delete after recovery = %+v", requests)
	}
}

func TestFinalReviewQuitRejectsConnectAfterTargetEnumeration(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	connectionA := env.connect(ctx, "work-a", "manager-a")
	connection, _ := env.svr.registry.find(connectionA)
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	connection.(*handler.ConnectOptions).AddRollbackFunc(func() error {
		close(cleanupStarted)
		<-releaseCleanup
		return nil
	})
	quitDone := make(chan error, 1)
	go func() { quitDone <- env.svr.Quit(&fakeQuitServer{ctx: context.Background()}) }()
	<-cleanupStarted

	stream, err := env.userClient.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = stream.Send(&rpc.ConnectRequest{Namespace: "work-b", ManagerNamespace: "manager-b", KubeconfigBytes: env.kubeconfig, Image: config.Image}); err != nil {
		t.Fatal(err)
	}
	_ = stream.CloseSend()
	var connectErr error
	for {
		_, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			connectErr = recvErr
			break
		}
	}
	close(releaseCleanup)
	if err := <-quitDone; err != nil {
		t.Fatalf("quit cleanup: %v", err)
	}
	if connectErr == nil || !strings.Contains(connectErr.Error(), lifecycle.ErrParentDeleting.Error()) {
		t.Fatalf("concurrent Connect error = %v, want daemon admission rejection", connectErr)
	}
	connectionB := "bbbbbbbbbbbb"
	if current, _ := env.svr.registry.find(connectionB); current != nil {
		t.Fatal("Connect escaped Quit admission and retained a user runtime")
	}
	if current, _ := env.root.registry.find(connectionB); current != nil {
		t.Fatal("Connect escaped Quit admission and retained a root runtime")
	}
	if record := env.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionB}]; record != nil && record.Phase != lifecycle.PhaseRemoved {
		t.Fatalf("Connect escaped Quit admission and left Store state: %+v", record)
	}
}

func TestFinalReviewConnectReadFailureDoesNotAssertMutationEvidence(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/default" {
			writeActionSyncJSON(w, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "00000000-0000-0000-0000-abc123def456"}})
			return
		}
		http.Error(w, "injected manager discovery read failure", http.StatusInternalServerError)
	}))
	defer api.Close()
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster: {server: %q}
contexts:
- name: context
  context: {cluster: cluster, user: user, namespace: default}
current-context: context
users:
- name: user
  user: {token: test}
`, api.URL)
	rootClient := &countingDaemonClient{}
	store := &actionSyncStore{state: lifecycle.NewState()}
	svr := &Server{resourceStore: store, GetClient: func(bool) (rpc.DaemonClient, error) { return rootClient, nil }}
	req := &rpc.ConnectRequest{Namespace: "default", ManagerNamespace: "default", KubeconfigBytes: kubeconfig}
	err := svr.redirectConnectToSudoDaemon(req, &fakeConnectServer{ctx: context.Background()}, logrus.New())
	if err == nil || !strings.Contains(err.Error(), "injected manager discovery read failure") {
		t.Fatalf("Connect error = %v, want API read failure", err)
	}
	if rootClient.connectCalls.Load() != 0 {
		t.Fatal("read-only manager failure reached root Connect")
	}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "abc123def456"}
	if record := store.Snapshot().Resources[connectionKey]; record != nil {
		t.Fatalf("read-only manager failure fabricated Connection: %+v", record)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, method := range methods {
		if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
			t.Fatalf("read-only manager failure unexpectedly exercised creation/update %s", method)
		}
	}
}

func TestFinalReviewEarlyConnectFailureLeavesNoStoreConnection(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	control := &handler.ConnectOptions{ConnectionID: "conn-no-side-effect", ManagerNamespace: "manager", WorkloadNamespace: "work"}
	svr := &Server{resourceStore: store}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	publishErr := errors.New("early SOCKS bind failure")
	adapter := ConnectionAdapter{server: svr, publish: func(context.Context, *controlSessionOperation) error { return publishErr }}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.ConnectionID}
	operation := &controlSessionOperation{connect: control}
	_, err := manager.Ensure(withControlSessionOperation(context.Background(), operation), lifecycle.ResourceRecord{
		Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, RecoveryPolicy: lifecycle.Recreate,
	})
	if !errors.Is(err, publishErr) {
		t.Fatalf("ensure error = %v, want early failure", err)
	}
	if record := store.Snapshot().Resources[connectionKey]; record != nil {
		t.Fatalf("no-side-effect Connect fabricated Store ownership: %+v", record)
	}
	if record := store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: control.ConnectionID}]; record != nil {
		t.Fatalf("no-side-effect Connect fabricated root record: %+v", record)
	}
}

func TestFinalReviewConcurrentSameSourceSyncHasSingleOwner(t *testing.T) {
	env := newActionSyncEnv(t)
	env.cloneStarted = make(chan struct{})
	env.cloneRelease = make(chan struct{})
	errs := make(chan error, 2)
	go func() { errs <- env.sync("deployments/a") }()
	<-env.cloneStarted
	go func() { errs <- env.sync("deployments/a") }()
	close(env.cloneRelease)
	var success, alreadyExists int
	for range 2 {
		err := <-errs
		switch {
		case err == nil:
			success++
		case errors.Is(err, lifecycle.ErrAlreadyExists):
			alreadyExists++
		default:
			t.Fatalf("unexpected concurrent sync error: %v", err)
		}
	}
	if success != 1 || alreadyExists != 1 {
		t.Fatalf("concurrent sync success=%d AlreadyExists=%d", success, alreadyExists)
	}
	if got := len(env.control.GetSyncSessions()); got != 1 {
		t.Fatalf("public sessions = %d, want one", got)
	}
	counts := map[string]int{}
	for _, event := range env.Events() {
		for _, prefix := range []string{"clone:", "worker:", "route:"} {
			if len(event) >= len(prefix) && event[:len(prefix)] == prefix {
				counts[prefix]++
			}
		}
	}
	for _, prefix := range []string{"clone:", "worker:", "route:"} {
		if counts[prefix] != 1 {
			t.Fatalf("events = %v, %s count = %d, want one", env.Events(), prefix, counts[prefix])
		}
	}
}

func TestFinalReviewStoreFallbackDoesNotSkipRootCleanup(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-store-fallback-root")
	env.control.RemoveSyncSession(env.sessionID)
	env.svr.removeSyncRuntime(env.sessionID)
	env.svr.resourceStore = nil
	env.svr.resources = nil
	storeErr := errors.New("store unavailable")
	env.svr.openResourceStore = func() (lifecycle.Store, error) { return nil, storeErr }

	err := env.svr.Quit(&fakeQuitServer{ctx: context.Background()})
	if !errors.Is(err, storeErr) {
		t.Fatalf("quit error = %v, want Store cause", err)
	}
	env.AssertEvents("disconnect-data-plane", "cleanup-control")
	if env.ConnectionExists("conn-store-fallback-root") {
		t.Fatal("successful fallback retained runtime connection")
	}
}

func TestFinalReviewProxyAndDisconnectSerializeDomainMutation(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	connectionID := env.connect(ctx, "work-a", "manager-a")
	env.manager.injectStarted = make(chan struct{})
	env.manager.injectRelease = make(chan struct{})
	proxyDone := make(chan error, 1)
	go func() {
		_, err := env.proxyError(ctx, "work-a", "manager-a", "concurrent")
		proxyDone <- err
	}()
	<-env.manager.injectStarted
	disconnectDone := make(chan error, 1)
	go func() {
		disconnectDone <- env.svr.Disconnect(&disconnectGraphStream{ctx: context.Background(), req: &rpc.DisconnectRequest{ConnectionID: &connectionID}})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		record := env.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}]
		if record != nil && (record.Phase == lifecycle.PhaseDeleting || record.Phase == lifecycle.PhaseRemoved) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Disconnect did not close Connection admission")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-disconnectDone:
		if err != nil {
			t.Fatalf("early Disconnect: %v", err)
		}
		disconnectDone = nil
	case <-time.After(100 * time.Millisecond):
		// Correct admission keeps Disconnect joined behind the in-flight Proxy.
	}
	close(env.manager.injectRelease)
	if err := <-proxyDone; err != nil {
		t.Fatalf("admitted Proxy failed: %v", err)
	}
	if disconnectDone != nil {
		if err := <-disconnectDone; err != nil {
			t.Fatalf("Disconnect after admitted Proxy: %v", err)
		}
	}
	configMap, err := env.clientset.CoreV1().ConfigMaps("manager-a").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var virtuals []controlplane.Virtual
	if err = yaml.Unmarshal([]byte(configMap.Data[config.KeyEnvoy]), &virtuals); err != nil {
		t.Fatal(err)
	}
	for _, virtual := range virtuals {
		if len(virtual.Rules) != 0 {
			t.Fatalf("Proxy published rules after graph cleanup: %+v", virtuals)
		}
	}
	if current, _ := env.svr.registry.find(connectionID); current != nil {
		t.Fatal("Disconnect lost the finalization race")
	}
}

func TestFinalReviewProductionProxyFailureUsesCompleteGraphCleanup(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	connectionID := env.connect(ctx, "work-a", "manager-a")
	connection, _ := env.svr.registry.find(connectionID)
	control := connection.(*handler.ConnectOptions)
	sessionID := lifecycle.StableID(connectionID, "work-a", "deployments.apps/web")
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager-a/" + config.ConfigMapPodTrafficManager}
	payload, err := json.Marshal(lifecyclestore.SyncPayload{
		WorkloadNamespace: "work-a", ManagerNamespace: "manager-a", Source: "deployments.apps/web", SourceUID: "source-uid", SessionID: sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	domain := lifecycle.DomainRef{Type: "sync", Version: 1, Payload: payload}
	if err = env.store.Update(func(state *lifecycle.State) error {
		state.Resources[sessionKey] = &lifecycle.ResourceRecord{Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive, DomainRef: domain}
		state.Resources[cloneKey] = &lifecycle.ResourceRecord{Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Phase: lifecycle.PhaseActive, DomainRef: domain, ObjectRef: lifecycle.ObjectRef{Namespace: "work-a", Name: "web-sync", Path: "deployments.apps/web-sync"}}
		state.Resources[routeKey] = &lifecycle.ResourceRecord{Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey}, Phase: lifecycle.PhaseActive, DomainRef: domain}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	options := newSyncOptions(&rpc.SyncRequest{Namespace: "work-a", KubeconfigBytes: env.kubeconfig}, "deployments.apps/web")
	if err = options.InitClient(util.InitFactoryByBytes([]byte(env.kubeconfig), "work-a")); err != nil {
		t.Fatal(err)
	}
	options.ConnectionID = connectionID
	options.SyncSessionID = sessionID
	options.SetRouteController(control)
	control.SetSyncSession(sessionID, options)
	session := NewSessionLifecycle(nil)
	env.svr.setSyncRuntime(sessionID, &syncRuntime{options: options, controller: control, session: session})

	env.manager.setInjectError(errors.New("injected proxy failure"))
	_, proxyErr := env.proxyError(ctx, "work-a", "manager-a", "failure")
	if proxyErr == nil {
		t.Fatal("missing production proxy failure")
	}
	if current, _ := env.svr.registry.find(connectionID); current != nil {
		t.Fatal("failed proxy full cleanup left the control runtime behind")
	}
	if current, _ := env.root.registry.find(connectionID); current != nil {
		t.Fatal("failed proxy full cleanup left the root data plane behind")
	}
	if env.svr.getSyncRuntime(sessionID) != nil || control.GetSyncSessions()[sessionID] != nil {
		t.Fatal("failed proxy full cleanup left sync runtime ownership behind")
	}
	if record := env.store.Snapshot().Resources[connectionKey]; record != nil && record.Phase != lifecycle.PhaseRemoved {
		t.Fatalf("connection Store phase after failed proxy = %+v", record)
	}
}
