package action

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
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

func TestFinalReviewProductionProxyFailureUsesCompleteGraphCleanup(t *testing.T) {
	env := newProductionAdmissionEnv(t)
	defer env.rootRPC.Close()
	ctx := context.Background()
	connectionID := env.connect(ctx, "work-a", "manager-a")
	connection, _ := env.svr.registry.find(connectionID)
	control := connection.(*handler.ConnectOptions)
	sessionID := lifecycle.StableID(connectionID, "deployments.apps/web")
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
