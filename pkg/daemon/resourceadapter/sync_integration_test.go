package resourceadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

const (
	syncTestConnectionID = "connection-a"
	syncTestNamespace    = "workloads"
)

type syncTestStore struct {
	mu    sync.Mutex
	state lifecycle.State
}

func newSyncTestStore() *syncTestStore {
	return &syncTestStore{state: lifecycle.NewState()}
}

func (s *syncTestStore) Snapshot() lifecycle.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Clone()
}

func (s *syncTestStore) Update(fn func(*lifecycle.State) error) error {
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

type syncLifecycleTestEnv struct {
	store    *syncTestStore
	manager  *lifecycle.Manager
	control  *handler.ConnectOptions
	client   *fake.Clientset
	hooks    SyncHooks
	uids     map[string]string
	failures map[string]bool

	mu       sync.Mutex
	events   []string
	sequence int
}

func newSyncLifecycleTestEnv(t *testing.T) *syncLifecycleTestEnv {
	t.Helper()
	store := newSyncTestStore()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: syncTestConnectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: syncTestNamespace + "/" + config.ConfigMapPodTrafficManager}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: syncTestConnectionID}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	client := fake.NewSimpleClientset(&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: syncTestNamespace, Name: config.ConfigMapPodTrafficManager, UID: types.UID("manager-uid"),
	}, Data: map[string]string{}})
	env := &syncLifecycleTestEnv{
		store: store, control: &handler.ConnectOptions{ConnectionID: syncTestConnectionID, ManagerNamespace: syncTestNamespace},
		client: client, uids: map[string]string{}, failures: map[string]bool{},
	}
	env.hooks = SyncHooks{
		ResolveSource: func(_ context.Context, source string) (string, string, error) {
			uid := env.uids[source]
			if uid == "" {
				uid = "uid-" + source
				env.uids[source] = uid
			}
			return source, uid, nil
		},
		EnsureClone: func(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			payload := syncTestPayload(t, record)
			target := "deployments/" + strings.TrimPrefix(payload.Source, "deployments/") + "-sync-" + string(payload.SourceUID[len(payload.SourceUID)-1])
			name := strings.TrimPrefix(target, "deployments/")
			env.record("clone:" + payload.Source)
			_, err := client.CoreV1().ConfigMaps(syncTestNamespace).Create(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: syncTestNamespace, Name: name, UID: types.UID("clone-uid-" + name),
				Labels: map[string]string{"source": payload.Source, "source-uid": payload.SourceUID},
			}}, metav1.CreateOptions{})
			if err != nil && !apierrors.IsAlreadyExists(err) {
				return lifecycle.Observation{}, err
			}
			observation := lifecycle.Observation{
				ObjectRef: lifecycle.ObjectRef{Namespace: syncTestNamespace, Name: name, UID: "clone-uid-" + name, Path: target},
				Health:    lifecycle.HealthHealthy,
			}
			if env.failures[payload.Source] {
				return observation, errors.New("injected clone failure")
			}
			return observation, nil
		},
		EnsureRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := syncTestPayload(t, record)
			clone := store.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: payload.SessionID}]
			env.record("route:" + payload.Source)
			cm, err := client.CoreV1().ConfigMaps(syncTestNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if err != nil {
				return err
			}
			cm.Data[payload.Source] = clone.ObjectRef.Path
			_, err = client.CoreV1().ConfigMaps(syncTestNamespace).Update(ctx, cm, metav1.UpdateOptions{})
			return err
		},
		DeleteRoute: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload := syncTestPayload(t, record)
			env.record("leave:" + payload.Source)
			cm, err := client.CoreV1().ConfigMaps(syncTestNamespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			delete(cm.Data, payload.Source)
			_, err = client.CoreV1().ConfigMaps(syncTestNamespace).Update(ctx, cm, metav1.UpdateOptions{})
			return err
		},
		DeleteClone: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			env.record("delete:" + record.ObjectRef.Path)
			err := client.CoreV1().ConfigMaps(syncTestNamespace).Delete(ctx, record.ObjectRef.Name, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		},
		StopWorkers: func(_ context.Context, record *lifecycle.ResourceRecord) error {
			payload := syncTestPayload(t, record)
			env.record("stop:" + payload.SessionID)
			return nil
		},
		Observe: func(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
		},
	}
	env.manager = lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindSyncSession: SyncAdapter{Hooks: env.hooks},
		lifecycle.KindSyncClone:   SyncCloneAdapter{Hooks: env.hooks},
		lifecycle.KindSyncRoute:   SyncRouteAdapter{Hooks: env.hooks},
	})
	return env
}

func syncTestPayload(t *testing.T, record *lifecycle.ResourceRecord) lifecyclestore.SyncPayload {
	t.Helper()
	var payload lifecyclestore.SyncPayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (e *syncLifecycleTestEnv) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *syncLifecycleTestEnv) Events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func (e *syncLifecycleTestEnv) sync(sources ...string) error {
	ctx := context.Background()
	var errs []error
	for _, source := range sources {
		canonical, uid, err := e.hooks.ResolveSource(ctx, source)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sessionID := lifecycle.StableID(syncTestConnectionID, canonical)
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
		if existing := e.manager.Snapshot().Resources[sessionKey]; existing != nil && existing.Phase != lifecycle.PhaseRemoved {
			var previous lifecyclestore.SyncPayload
			if err = json.Unmarshal(existing.DomainRef.Payload, &previous); err != nil {
				errs = append(errs, err)
				continue
			}
			if previous.SourceUID != uid {
				errs = append(errs, fmt.Errorf("sync %s: %w", canonical, lifecycle.ErrResourceConflict))
				continue
			}
			if existing.Phase == lifecycle.PhaseActive {
				errs = append(errs, fmt.Errorf("sync %s: %w", canonical, lifecycle.ErrAlreadyExists))
				continue
			}
		}
		e.sequence++
		payload := lifecyclestore.SyncPayload{SessionID: sessionID, Source: canonical, SourceUID: uid, WorkloadNamespace: syncTestNamespace}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		domain := lifecycle.DomainRef{Type: "sync", Version: 1, Payload: raw}
		connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: syncTestConnectionID}
		cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
		routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
		records := []lifecycle.ResourceRecord{
			{Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: fmt.Sprintf("operation-%d", e.sequence)},
			{Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain},
			{Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Requires: []lifecycle.ResourceKey{{Kind: lifecycle.KindDataPlane, ID: syncTestConnectionID}, {Kind: lifecycle.KindTrafficManager, ID: syncTestNamespace + "/" + config.ConfigMapPodTrafficManager}, cloneKey}, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain},
		}
		if err = e.manager.EnsureGraph(ctx, records); err != nil {
			errs = append(errs, fmt.Errorf("sync %s: %w", canonical, err))
			continue
		}
		e.control.SetSyncSession(sessionID, &handler.SyncOptions{
			WorkloadNamespace: syncTestNamespace, Workloads: []string{canonical},
			TargetWorkloadNames: map[string]string{canonical: e.manager.Snapshot().Resources[cloneKey].ObjectRef.Path},
		})
	}
	return errors.Join(errs...)
}

func (e *syncLifecycleTestEnv) unsync(selectors ...string) error {
	snapshot := e.manager.Snapshot()
	selected := map[string]struct{}{}
	var errs []error
	for key, record := range snapshot.Resources {
		if key.Kind != lifecycle.KindSyncSession || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		var payload lifecyclestore.SyncPayload
		if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
			errs = append(errs, err)
			continue
		}
		if len(selectors) == 0 {
			selected[key.ID] = struct{}{}
			continue
		}
		clone := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: key.ID}]
		for _, selector := range selectors {
			if selector == payload.Source || (clone != nil && (selector == clone.ObjectRef.Path || selector == clone.ObjectRef.Name)) {
				selected[key.ID] = struct{}{}
			}
		}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(selected)) {
		if err := e.manager.Delete(context.Background(), lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}); err != nil {
			errs = append(errs, err)
			continue
		}
		e.control.RemoveSyncSession(sessionID)
	}
	return errors.Join(errs...)
}

func (e *syncLifecycleTestEnv) sessionCount() int { return len(e.control.GetSyncSessions()) }

func TestSyncLifecycleMultipleSourcesAndPartialUnsync(t *testing.T) {
	env := newSyncLifecycleTestEnv(t)
	if err := env.sync("deployments/a", "deployments/b"); err != nil {
		t.Fatal(err)
	}
	if got := env.sessionCount(); got != 2 {
		t.Fatalf("sessions=%d", got)
	}
	if err := env.sync("deployments/a"); !errors.Is(err, lifecycle.ErrAlreadyExists) {
		t.Fatalf("duplicate sync must conflict: %v", err)
	}
	env.uids["deployments/a"] = "replacement-uid"
	if err := env.sync("deployments/a"); !errors.Is(err, lifecycle.ErrResourceConflict) {
		t.Fatalf("same-name source with a new UID must conflict: %v", err)
	}

	beforeUnsync := len(env.Events())
	env.unsync("deployments/a-sync-a")
	if got := env.sessionCount(); got != 1 {
		t.Fatalf("remaining=%d", got)
	}
	sessionAID := lifecycle.StableID(syncTestConnectionID, "deployments/a")
	assertEventOrder(t, env.Events()[beforeUnsync:], "leave:deployments/a", "delete:deployments/a-sync-a", "stop:"+sessionAID)
	for _, event := range env.Events()[beforeUnsync:] {
		if strings.Contains(event, "deployments/b") {
			t.Fatalf("partial unsync affected deployments/b: %s", event)
		}
	}
	cm, err := env.client.CoreV1().ConfigMaps(syncTestNamespace).Get(context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cm.Data["deployments/a"]; exists {
		t.Fatal("unsync left the selected route in the ConfigMap")
	}
	if cm.Data["deployments/b"] == "" {
		t.Fatal("partial unsync removed the unselected route")
	}
	if err := env.sync("deployments/a"); err != nil {
		t.Fatalf("sync after successful unsync: %v", err)
	}
}

func TestSyncPartialFailureKeepsEarlierSession(t *testing.T) {
	env := newSyncLifecycleTestEnv(t)
	env.failures["deployments/b"] = true
	err := env.sync("deployments/a", "deployments/b")
	if err == nil {
		t.Fatal("partial failure must be returned by the operation")
	}
	if got := env.sessionCount(); got != 1 {
		t.Fatalf("only the successful source may be registered, got %d sessions", got)
	}
	snapshot := env.manager.Snapshot()
	for source, want := range map[string]lifecycle.Phase{"deployments/a": lifecycle.PhaseActive, "deployments/b": lifecycle.PhaseCleanupPending} {
		key := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID(syncTestConnectionID, source)}
		record := snapshot.Resources[key]
		if record == nil || record.Phase != want {
			t.Fatalf("%s phase=%+v, want %s", source, record, want)
		}
	}
	cloneB := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: lifecycle.StableID(syncTestConnectionID, "deployments/b")}]
	if cloneB == nil || cloneB.ObjectRef.IsZero() || cloneB.Phase != lifecycle.PhaseCleanupPending {
		t.Fatalf("failed clone must retain its object reference for cleanup: %+v", cloneB)
	}
	if env.control.GetSyncSessions()[lifecycle.StableID(syncTestConnectionID, "deployments/a")] == nil {
		t.Fatal("a later source failure rolled back the earlier session metadata")
	}
}

func TestSyncDeletionHooksAreMandatory(t *testing.T) {
	tests := []struct {
		name      string
		disable   func(*SyncHooks)
		wantError string
	}{
		{name: "delete route", disable: func(hooks *SyncHooks) { hooks.DeleteRoute = nil }, wantError: "sync route delete hook is required"},
		{name: "delete clone", disable: func(hooks *SyncHooks) { hooks.DeleteClone = nil }, wantError: "sync clone delete hook is required"},
		{name: "stop workers", disable: func(hooks *SyncHooks) { hooks.StopWorkers = nil }, wantError: "sync worker stop hook is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncLifecycleTestEnv(t)
			if err := env.sync("deployments/a"); err != nil {
				t.Fatal(err)
			}
			hooks := env.hooks
			tt.disable(&hooks)
			env.manager = lifecycle.NewManager(env.store, map[lifecycle.Kind]lifecycle.Adapter{
				lifecycle.KindSyncSession: SyncAdapter{Hooks: hooks},
				lifecycle.KindSyncClone:   SyncCloneAdapter{Hooks: hooks},
				lifecycle.KindSyncRoute:   SyncRouteAdapter{Hooks: hooks},
			})
			err := env.unsync("deployments/a")
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("missing deletion hook error=%v, want %q", err, tt.wantError)
			}
			if got := env.sessionCount(); got != 1 {
				t.Fatalf("missing deletion hook discarded runtime metadata: %d", got)
			}
			key := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID(syncTestConnectionID, "deployments/a")}
			if got := env.manager.Snapshot().Resources[key].Phase; got != lifecycle.PhaseCleanupPending {
				t.Fatalf("missing deletion hook phase=%s, want CleanupPending", got)
			}
		})
	}
}

func TestSyncDeletionNotFoundConverges(t *testing.T) {
	env := newSyncLifecycleTestEnv(t)
	if err := env.sync("deployments/a"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := env.client.CoreV1().ConfigMaps(syncTestNamespace).Delete(ctx, config.ConfigMapPodTrafficManager, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := env.client.CoreV1().ConfigMaps(syncTestNamespace).Delete(ctx, "a-sync-a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := env.unsync("deployments/a"); err != nil {
		t.Fatalf("NotFound must be successful cleanup: %v", err)
	}
	if got := env.sessionCount(); got != 0 {
		t.Fatalf("NotFound cleanup retained metadata: %d", got)
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID(syncTestConnectionID, "deployments/a")}
	if got := env.manager.Snapshot().Resources[key].Phase; got != lifecycle.PhaseRemoved {
		t.Fatalf("NotFound cleanup phase=%s", got)
	}
}

func TestSyncObserveFallsBackToRecordedState(t *testing.T) {
	record := &lifecycle.ResourceRecord{
		ObjectRef: lifecycle.ObjectRef{Namespace: "ns", Name: "clone", UID: "uid"},
		Health:    lifecycle.HealthUnhealthy, Revision: 7,
	}
	observation, err := (SyncAdapter{}).Observe(context.Background(), record)
	if err != nil {
		t.Fatal(err)
	}
	if observation.ObjectRef != record.ObjectRef || observation.Health != record.Health || observation.Revision != record.Revision {
		t.Fatalf("observation=%+v, want recorded state", observation)
	}
}

func assertEventOrder(t *testing.T, events []string, expected ...string) {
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
