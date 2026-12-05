package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestSyncRPCNamespaceScopedIdentityLifecycle(t *testing.T) {
	const (
		canonical  = "deployments.apps/authors"
		requested  = "deploy/authors"
		namespaceA = "namespace-a"
		namespaceB = "namespace-b"
	)
	env := newActionSyncEnv(t)
	env.uniqueCloneNames = true
	sourceUIDs := map[string]string{namespaceA: "uid-a", namespaceB: "uid-b"}
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, namespace, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		uid := sourceUIDs[namespace]
		if uid == "" {
			return "", "", fmt.Errorf("unexpected namespace %s", namespace)
		}
		return canonical, uid, nil
	}
	env.control.OwnerID = "owner"
	env.control.RequestRaw = mustMarshalConnectRequest(&rpc.ConnectRequest{
		ConnectionID: actionSyncConnectionID, Namespace: "work", ManagerNamespace: "manager", KubeconfigBytes: actionSyncKubeconfig,
	})

	if err := env.syncInNamespace(namespaceA, requested); err != nil {
		t.Fatalf("sync source in namespace A: %v", err)
	}
	if err := env.syncInNamespace(namespaceB, requested); err != nil {
		t.Fatalf("same canonical source in namespace B must have an independent identity: %v", err)
	}
	sessionAID := lifecycle.StableID(actionSyncConnectionID, namespaceA, canonical)
	sessionBID := lifecycle.StableID(actionSyncConnectionID, namespaceB, canonical)
	if sessionAID == sessionBID {
		t.Fatal("namespace-scoped session IDs must differ")
	}
	if got := len(env.control.GetSyncSessions()); got != 2 {
		t.Fatalf("published sessions=%d, want two independent namespaces", got)
	}
	for _, tc := range []struct {
		namespace string
		sessionID string
		uid       string
	}{
		{namespace: namespaceA, sessionID: sessionAID, uid: "uid-a"},
		{namespace: namespaceB, sessionID: sessionBID, uid: "uid-b"},
	} {
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: tc.sessionID}
		record := env.manager.Snapshot().Resources[sessionKey]
		if record == nil || record.Phase != lifecycle.PhaseActive {
			t.Fatalf("session %s record=%+v, want Active", tc.sessionID, record)
		}
		payload := actionSyncPayload(t, record)
		if payload.Source != canonical || payload.WorkloadNamespace != tc.namespace || payload.SourceUID != tc.uid || payload.SessionID != tc.sessionID {
			t.Errorf("namespace %s payload lost its independent identity: %+v", tc.namespace, payload)
		}
		options := env.control.GetSyncSessions()[tc.sessionID]
		if options == nil || options.WorkloadNamespace != tc.namespace || options.TargetWorkloadNames[canonical] == "" {
			t.Errorf("namespace %s runtime metadata=%+v", tc.namespace, options)
		}
		if clone := env.manager.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: tc.sessionID}]; clone == nil || clone.ObjectRef.Namespace != tc.namespace {
			t.Errorf("namespace %s clone record=%+v", tc.namespace, clone)
		}
	}

	if err := env.syncInNamespace(namespaceA, requested); !errors.Is(err, lifecycle.ErrAlreadyExists) {
		t.Fatalf("active retry in the same namespace must return AlreadyExists: %v", err)
	}
	sourceUIDs[namespaceA] = "uid-a-changed"
	if err := env.syncInNamespace(namespaceA, requested); !errors.Is(err, lifecycle.ErrResourceConflict) {
		t.Fatalf("changed source UID in the same namespace must return ResourceConflict: %v", err)
	}
	sourceUIDs[namespaceA] = "uid-a"
	if err := env.syncInNamespace(namespaceB, requested); !errors.Is(err, lifecycle.ErrAlreadyExists) {
		t.Fatalf("namespace A UID validation must not affect namespace B: %v", err)
	}

	// Rebuild both deletion runtimes from the same real Store and Manager. Recovery
	// must preserve the namespace as part of each identity rather than merging by Source.
	recovered := &Server{
		LogFile: env.svr.LogFile, resources: env.manager, resourceStore: env.svr.resourceStore,
		registry:          connectionRegistry{list: []handler.Connection{env.control}, currentID: actionSyncConnectionID},
		resolveSyncSource: env.svr.resolveSyncSource,
	}
	if err := recovered.restoreSyncRuntimes(context.Background()); err != nil {
		t.Fatalf("restore two namespace-scoped sync identities: %v", err)
	}
	env.svr = recovered
	if got := len(env.control.GetSyncSessions()); got != 2 {
		t.Fatalf("recovered sessions=%d, want two", got)
	}
	for _, tc := range []struct {
		namespace string
		sessionID string
	}{{namespaceA, sessionAID}, {namespaceB, sessionBID}} {
		runtime := recovered.getSyncRuntime(tc.sessionID)
		if runtime == nil || runtime.options.WorkloadNamespace != tc.namespace || runtime.options.TargetWorkloadNames[canonical] == "" {
			t.Errorf("recovered namespace %s runtime=%+v", tc.namespace, runtime)
		}
	}

	// UnsyncRequest has no namespace. A shared alias is inherently ambiguous and
	// must fail closed without deleting either graph.
	if err := env.unsync(requested); !errors.Is(err, lifecycle.ErrResourceConflict) {
		t.Fatalf("same alias across namespaces must return ResourceConflict: %v", err)
	}
	if env.control.GetSyncSessions()[sessionAID] == nil || env.control.GetSyncSessions()[sessionBID] == nil {
		t.Fatal("ambiguous unsync removed a namespace session")
	}
	cloneA := env.control.GetSyncSessions()[sessionAID].TargetWorkloadNames[canonical]
	cloneB := env.control.GetSyncSessions()[sessionBID].TargetWorkloadNames[canonical]
	if cloneA == cloneB {
		t.Fatalf("test requires unique clone selectors, both are %q", cloneA)
	}
	if err := env.unsync(cloneB); err != nil {
		t.Fatalf("unsync namespace B by unique clone path: %v", err)
	}
	if env.control.GetSyncSessions()[sessionAID] == nil || recovered.getSyncRuntime(sessionAID) == nil {
		t.Fatal("unsync B removed namespace A")
	}
	if env.control.GetSyncSessions()[sessionBID] != nil || recovered.getSyncRuntime(sessionBID) != nil {
		t.Fatal("unsync B left its own session behind")
	}
	if got := env.manager.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionAID}].Phase; got != lifecycle.PhaseActive {
		t.Fatalf("namespace A phase after unsync B=%s, want Active", got)
	}
	if err := env.unsync(cloneA); err != nil {
		t.Fatalf("final unsync namespace A by unique clone path: %v", err)
	}
}

func TestSyncRPCLegacySessionNamespaceCompatibility(t *testing.T) {
	const (
		canonical  = "deployments.apps/authors"
		requested  = "deploy/authors"
		namespaceA = "legacy-a"
		namespaceB = "legacy-b"
	)
	env := newActionSyncEnv(t)
	env.uniqueCloneNames = true
	sourceUIDs := map[string]string{namespaceA: "uid-legacy-a", namespaceB: "uid-legacy-b"}
	env.svr.resolveSyncSource = func(_ context.Context, _ *handler.ConnectOptions, namespace, source string) (string, string, error) {
		if source != requested && source != canonical {
			return "", "", fmt.Errorf("unexpected source %s", source)
		}
		uid := sourceUIDs[namespace]
		if uid == "" {
			return "", "", fmt.Errorf("unexpected namespace %s", namespace)
		}
		return canonical, uid, nil
	}
	env.routeFailures[canonical] = true
	if err := env.syncInNamespace(namespaceA, requested); err == nil || !strings.Contains(err.Error(), "injected route publication failure") {
		t.Fatalf("seed pending legacy graph: %v", err)
	}
	legacyID := lifecycle.StableID(actionSyncConnectionID, canonical)
	freshAID := lifecycle.StableID(actionSyncConnectionID, namespaceA, canonical)
	generatedID := rekeyActionSyncGraphToLegacy(t, env, legacyID)
	runtime := env.svr.getSyncRuntime(legacyID)
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: legacyID}
	cloneBefore := env.manager.Snapshot().Resources[cloneKey].ObjectRef
	if runtime == nil || cloneBefore.IsZero() {
		t.Fatalf("legacy pending runtime=%p clone=%+v", runtime, cloneBefore)
	}
	// Older v2 records may not know SourceUID. A retry must fill it from the
	// resolved source rather than treating unknown as a UID change.
	if err := env.svr.resourceStore.Update(func(state *lifecycle.State) error {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			key := lifecycle.ResourceKey{Kind: kind, ID: legacyID}
			record := state.Resources[key]
			payload := actionSyncPayload(t, record)
			payload.SourceUID = ""
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			record.DomainRef.Payload = raw
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	env.routeFailures[canonical] = false
	if err := env.syncInNamespace(namespaceA, requested); err != nil {
		t.Fatalf("retry legacy pending graph with unknown previous UID: %v", err)
	}
	if got := env.svr.getSyncRuntime(legacyID); got != runtime {
		t.Fatalf("legacy retry replaced runtime %p with %p", runtime, got)
	}
	if got := env.manager.Snapshot().Resources[cloneKey].ObjectRef; got != cloneBefore {
		t.Fatalf("legacy retry changed clone from %+v to %+v", cloneBefore, got)
	}
	if got := env.eventCount("clone:" + canonical); got != 1 {
		t.Fatalf("legacy retry created %d clone graphs, want one", got)
	}
	if generatedID != legacyID {
		if record := env.manager.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: generatedID}]; record != nil && record.Phase != lifecycle.PhaseRemoved {
			t.Fatalf("legacy retry left a second graph under %s", generatedID)
		}
		if env.svr.getSyncRuntime(generatedID) != nil {
			t.Fatalf("legacy retry left a second runtime under %s", generatedID)
		}
	}
	if env.svr.getSyncRuntime(freshAID) != nil {
		t.Fatalf("legacy retry created fresh namespace key %s instead of reusing the old key", freshAID)
	}
	if got := actionSyncPayload(t, env.manager.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: legacyID}]).SourceUID; got != "uid-legacy-a" {
		t.Fatalf("legacy retry did not persist resolved source UID: %q", got)
	}
	if err := env.syncInNamespace(namespaceA, requested); !errors.Is(err, lifecycle.ErrAlreadyExists) {
		t.Fatalf("active legacy duplicate must return AlreadyExists: %v", err)
	}
	sourceUIDs[namespaceA] = "uid-legacy-a-changed"
	if err := env.syncInNamespace(namespaceA, requested); !errors.Is(err, lifecycle.ErrResourceConflict) {
		t.Fatalf("known legacy source UID change must return ResourceConflict: %v", err)
	}
	sourceUIDs[namespaceA] = "uid-legacy-a"

	if err := env.syncInNamespace(namespaceB, requested); err != nil {
		t.Fatalf("different namespace must not inherit the legacy key or UID: %v", err)
	}
	freshBID := lifecycle.StableID(actionSyncConnectionID, namespaceB, canonical)
	if env.control.GetSyncSessions()[legacyID] == nil || env.control.GetSyncSessions()[freshBID] == nil {
		t.Fatalf("legacy and namespace B sessions must coexist: %+v", env.control.GetSyncSessions())
	}
}

func rekeyActionSyncGraphToLegacy(t *testing.T, env *actionSyncEnv, legacyID string) string {
	t.Helper()
	snapshot := env.manager.Snapshot()
	var generatedID string
	for _, key := range snapshot.SortedKeys() {
		if key.Kind == lifecycle.KindSyncSession && snapshot.Resources[key].Phase != lifecycle.PhaseRemoved {
			if generatedID != "" {
				t.Fatal("test requires exactly one source graph")
			}
			generatedID = key.ID
		}
	}
	if generatedID == "" {
		t.Fatal("pending source graph not found")
	}
	if generatedID == legacyID {
		return generatedID
	}
	oldSessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: generatedID}
	newSessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: legacyID}
	oldCloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: generatedID}
	newCloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: legacyID}
	oldRouteKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: generatedID}
	newRouteKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: legacyID}
	if err := env.svr.resourceStore.Update(func(state *lifecycle.State) error {
		session := state.Resources[oldSessionKey]
		clone := state.Resources[oldCloneKey]
		route := state.Resources[oldRouteKey]
		if session == nil || clone == nil || route == nil {
			return errors.New("incomplete source graph")
		}
		delete(state.Resources, oldSessionKey)
		delete(state.Resources, oldCloneKey)
		delete(state.Resources, oldRouteKey)
		session.Key = newSessionKey
		clone.Key = newCloneKey
		clone.Owner = &newSessionKey
		route.Key = newRouteKey
		route.Owner = &newSessionKey
		for i, required := range route.Requires {
			if required == oldCloneKey {
				route.Requires[i] = newCloneKey
			}
		}
		for _, record := range []*lifecycle.ResourceRecord{session, clone, route} {
			payload := actionSyncPayload(t, record)
			payload.SessionID = legacyID
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			record.DomainRef.Payload = raw
			state.Resources[record.Key] = record
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.svr.syncRuntimeMu.Lock()
	runtime := env.svr.syncRuntimes[generatedID]
	delete(env.svr.syncRuntimes, generatedID)
	env.svr.syncRuntimes[legacyID] = runtime
	env.svr.syncRuntimeMu.Unlock()
	if runtime != nil {
		runtime.options.SyncSessionID = legacyID
	}
	env.control.RemoveSyncSession(generatedID)
	return generatedID
}

func TestPersistenceNamespaceScopedSyncSessionsSurviveStoreMigration(t *testing.T) {
	const canonical = "deployments.apps/authors"
	sessionAID := lifecycle.StableID("conn", "namespace-a", canonical)
	sessionBID := lifecycle.StableID("conn", "namespace-b", canonical)
	record := &connectionRecord{ConnectionID: "conn", OwnerID: "owner", ManagerNamespace: "manager", WorkloadNamespace: "work", SyncSessions: []*syncRecord{
		{SessionID: sessionAID, WorkloadNamespace: "namespace-a", Workloads: []string{canonical}, TargetWorkloadNames: map[string]string{canonical: "deployments/authors-sync-a"}},
		{SessionID: sessionBID, WorkloadNamespace: "namespace-b", Workloads: []string{canonical}, TargetWorkloadNames: map[string]string{canonical: "deployments/authors-sync-b"}},
	}}
	svr, _, _ := restoreSyncRecordForTest(t, record)
	connection, _ := svr.registry.find("conn")
	control, ok := connection.(*handler.ConnectOptions)
	if !ok {
		t.Fatalf("namespace-scoped legacy graph was not replayed: %T", connection)
	}
	sessions := control.GetSyncSessions()
	if len(sessions) != 2 || sessions[sessionAID] == nil || sessions[sessionBID] == nil {
		t.Fatalf("migrated sessions=%+v, want both namespace identities", sessions)
	}
	for _, tc := range []struct {
		sessionID string
		namespace string
	}{{sessionAID, "namespace-a"}, {sessionBID, "namespace-b"}} {
		key := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: tc.sessionID}
		stored := svr.resources.Snapshot().Resources[key]
		if stored == nil || stored.Phase != lifecycle.PhaseActive {
			t.Fatalf("migrated session %s=%+v", tc.sessionID, stored)
		}
		payload := actionSyncPayload(t, stored)
		if payload.Source != canonical || payload.WorkloadNamespace != tc.namespace || payload.SessionID != tc.sessionID {
			t.Errorf("migrated payload for %s=%+v", tc.namespace, payload)
		}
		if svr.getSyncRuntime(tc.sessionID) == nil {
			t.Errorf("migration did not restore runtime for %s", tc.sessionID)
		}
	}
}

func TestSyncMetadataRestoreScopesSourceClaimsByNamespace(t *testing.T) {
	const canonical = "deployments.apps/authors"
	control := &handler.ConnectOptions{ConnectionID: actionSyncConnectionID, WorkloadNamespace: "work"}
	svr := &Server{registry: connectionRegistry{list: []handler.Connection{control}, currentID: actionSyncConnectionID}}
	sessionAID := lifecycle.StableID(actionSyncConnectionID, "namespace-a", canonical)
	sessionBID := lifecycle.StableID(actionSyncConnectionID, "namespace-b", canonical)
	record := &connectionRecord{ConnectionID: actionSyncConnectionID, SyncSessions: []*syncRecord{
		{SessionID: sessionAID, WorkloadNamespace: "namespace-a", Workloads: []string{canonical}},
		{SessionID: sessionBID, WorkloadNamespace: "namespace-b", Workloads: []string{canonical}},
	}}
	if err := svr.restoreSyncMetadata(record); err != nil {
		t.Fatalf("restore identical canonical sources in independent namespaces: %v", err)
	}
	sessions := control.GetSyncSessions()
	if len(sessions) != 2 || sessions[sessionAID].WorkloadNamespace != "namespace-a" || sessions[sessionBID].WorkloadNamespace != "namespace-b" {
		t.Fatalf("restored namespace identities=%+v", sessions)
	}
}
