package lifecycle

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type fakeAdapter struct {
	ensure        Observation
	ensureErr     error
	ensureErrOnce error
	deleteErr     error
	observed      Observation
	observeErr    error
	ensureCalls   int
	deleteCalls   int
	observeCalls  int
	name          string
	calls         *callLog
	onEnsure      func(*ResourceRecord)
	onDelete      func(*ResourceRecord)
}

func (f *fakeAdapter) Ensure(_ context.Context, record *ResourceRecord) (Observation, error) {
	f.ensureCalls++
	if f.calls != nil {
		f.calls.add("ensure", f.name)
	}
	if f.onEnsure != nil {
		f.onEnsure(record)
	}
	ensureErr := f.ensureErr
	if f.ensureErrOnce != nil {
		ensureErr = f.ensureErrOnce
		f.ensureErrOnce = nil
	}
	return f.ensure, ensureErr
}

func (f *fakeAdapter) Delete(_ context.Context, record *ResourceRecord) error {
	f.deleteCalls++
	if f.calls != nil {
		f.calls.add("delete", f.name)
	}
	if f.onDelete != nil {
		f.onDelete(record)
	}
	return f.deleteErr
}

func (f *fakeAdapter) Observe(_ context.Context, _ *ResourceRecord) (Observation, error) {
	f.observeCalls++
	if f.calls != nil {
		f.calls.add("observe", f.name)
	}
	return f.observed, f.observeErr
}

type callLog struct {
	entries []string
}

func (c *callLog) add(operation, name string) {
	c.entries = append(c.entries, operation+":"+name)
}

type memoryStore struct {
	state State
}

func newMemoryStore() *memoryStore {
	return &memoryStore{state: NewState()}
}

func (m *memoryStore) Snapshot() State {
	return m.state.Clone()
}

func (m *memoryStore) Update(fn func(*State) error) error {
	next := m.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	next.StoreRevision++
	if err := ValidateState(next); err != nil {
		return err
	}
	m.state = next
	return nil
}

func (m *memoryStore) put(record ResourceRecord) {
	r := record
	m.state.Resources[r.Key] = &r
}

func TestEnsureFailureRetainsPartialObject(t *testing.T) {
	store := newMemoryStore()
	key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	adapter := &fakeAdapter{
		ensure:    Observation{ObjectRef: ObjectRef{Namespace: "default", Name: "web-sync-a"}},
		ensureErr: errors.New("wait failed"),
	}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, Phase: PhaseCreating})
	if err == nil {
		t.Fatal("missing ensure error")
	}
	got := store.state.Resources[key]
	if got == nil || got.Phase != PhaseCleanupPending || got.ObjectRef.Name != "web-sync-a" {
		t.Fatalf("state=%+v", got)
	}
	if got.Health != HealthUnknown || got.LastError != "wait failed" {
		t.Fatalf("partial failure did not retain retry metadata: %+v", got)
	}
}

func TestDeleteKeepsRequiredDataPlaneForFailedRoute(t *testing.T) {
	store := newMemoryStore()
	conn := ResourceKey{Kind: KindConnection, ID: "c"}
	data := ResourceKey{Kind: KindDataPlane, ID: "c"}
	session := ResourceKey{Kind: KindSyncSession, ID: "s"}
	route := ResourceKey{Kind: KindSyncRoute, ID: "s"}
	store.put(ResourceRecord{Key: conn, Phase: PhaseActive})
	store.put(ResourceRecord{Key: data, Owner: &conn, Phase: PhaseActive})
	store.put(ResourceRecord{Key: session, Owner: &conn, Phase: PhaseActive})
	store.put(ResourceRecord{Key: route, Owner: &session, Requires: []ResourceKey{data}, Phase: PhaseActive})
	routeErr := errors.New("manager unavailable")
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:  &fakeAdapter{},
		KindDataPlane:   &fakeAdapter{},
		KindSyncSession: &fakeAdapter{},
		KindSyncRoute:   &fakeAdapter{deleteErr: routeErr},
	})

	err := manager.Delete(context.Background(), conn)
	if !errors.Is(err, routeErr) {
		t.Fatalf("delete error=%v, want route failure", err)
	}
	if got := store.state.Resources[data].Phase; got != PhaseActive {
		t.Fatalf("data plane phase=%s", got)
	}
	if got := store.state.Resources[session].Phase; got != PhaseActive {
		t.Fatalf("failed route owner phase=%s", got)
	}
	if got := store.state.Resources[conn].Phase; got != PhaseCleanupPending {
		t.Fatalf("connection phase=%s", got)
	}
	if got := store.state.Resources[conn].LastError; got != ErrDependencyCleanupPending.Error() {
		t.Fatalf("connection last error=%q", got)
	}
}

func TestEnsureCrashBoundaries(t *testing.T) {
	tests := []struct {
		name        string
		observation Observation
		ensureErr   error
		wantPhase   Phase
		wantStored  bool
	}{
		{name: "before side effect", ensureErr: errors.New("dial"), wantStored: false},
		{name: "after side effect", observation: Observation{ObjectRef: ObjectRef{Name: "clone"}}, ensureErr: errors.New("wait"), wantPhase: PhaseCleanupPending, wantStored: true},
		{name: "created", observation: Observation{ObjectRef: ObjectRef{Name: "clone"}, Health: HealthHealthy}, wantPhase: PhaseActive, wantStored: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newMemoryStore()
			key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
			adapter := &fakeAdapter{ensure: tt.observation, ensureErr: tt.ensureErr}
			manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

			observation, err := manager.Ensure(context.Background(), ResourceRecord{Key: key})
			if !errors.Is(err, tt.ensureErr) {
				t.Fatalf("Ensure error=%v, want %v", err, tt.ensureErr)
			}
			if !reflect.DeepEqual(observation, tt.observation) {
				t.Fatalf("observation=%+v, want %+v", observation, tt.observation)
			}
			got := store.state.Resources[key]
			if (got != nil) != tt.wantStored {
				t.Fatalf("stored=%v, want %v", got != nil, tt.wantStored)
			}
			if got != nil && got.Phase != tt.wantPhase {
				t.Fatalf("phase=%s, want %s", got.Phase, tt.wantPhase)
			}
			if got != nil && tt.ensureErr == nil && got.Health != HealthHealthy {
				t.Fatalf("health=%s, want healthy", got.Health)
			}
			if adapter.ensureCalls != 1 {
				t.Fatalf("ensure calls=%d", adapter.ensureCalls)
			}
		})
	}
}

func TestEnsureWritesCreatingBeforeSideEffects(t *testing.T) {
	store := newMemoryStore()
	key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	planned := ObjectRef{Namespace: "default", Name: "planned"}
	var creatingRevision uint64
	adapter := &fakeAdapter{ensure: Observation{ObjectRef: ObjectRef{Namespace: "default", Name: "actual"}, Health: HealthHealthy}}
	adapter.onEnsure = func(record *ResourceRecord) {
		if record.Phase != PhaseCreating || record.Health != HealthUnknown {
			t.Errorf("adapter received phase=%s health=%s", record.Phase, record.Health)
		}
		if record.OperationID == "" {
			t.Error("adapter received empty operation ID")
		}
		stored := store.state.Resources[key]
		if stored == nil {
			t.Error("Creating record was not committed before Ensure")
			return
		}
		if stored.Phase != PhaseCreating || stored.ObjectRef != planned || stored.OperationID != record.OperationID {
			t.Errorf("write-ahead record=%+v", stored)
		}
		creatingRevision = stored.Revision
	}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, ObjectRef: planned, Revision: 3})
	if err != nil {
		t.Fatal(err)
	}
	got := store.state.Resources[key]
	if got.Phase != PhaseActive || got.ObjectRef.Name != "actual" || got.OperationID == "" {
		t.Fatalf("active record=%+v", got)
	}
	if creatingRevision != 4 || got.Revision != 5 {
		t.Fatalf("revision sequence creating=%d active=%d", creatingRevision, got.Revision)
	}
}

func TestEnsureRejectsDeletingParent(t *testing.T) {
	for _, phase := range []Phase{PhaseDeleting, PhaseCleanupPending, PhaseRemoved} {
		t.Run(string(phase), func(t *testing.T) {
			store := newMemoryStore()
			parent := ResourceKey{Kind: KindSyncSession, ID: "s"}
			child := ResourceKey{Kind: KindSyncClone, ID: "c"}
			store.put(ResourceRecord{Key: parent, Phase: phase})
			adapter := &fakeAdapter{}
			manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

			_, err := manager.Ensure(context.Background(), ResourceRecord{Key: child, Owner: &parent})
			if !errors.Is(err, ErrParentDeleting) {
				t.Fatalf("Ensure error=%v", err)
			}
			if adapter.ensureCalls != 0 || store.state.StoreRevision != 0 {
				t.Fatalf("rejected Ensure had side effects: calls=%d revision=%d", adapter.ensureCalls, store.state.StoreRevision)
			}
		})
	}
}

func TestEnsureGraphCreatesDependenciesBeforeDependents(t *testing.T) {
	store := newMemoryStore()
	conn := ResourceKey{Kind: KindConnection, ID: "c"}
	managerKey := ResourceKey{Kind: KindTrafficManager, ID: "m"}
	data := ResourceKey{Kind: KindDataPlane, ID: "c"}
	session := ResourceKey{Kind: KindSyncSession, ID: "s"}
	clone := ResourceKey{Kind: KindSyncClone, ID: "s"}
	route := ResourceKey{Kind: KindSyncRoute, ID: "s"}
	calls := &callLog{}
	adapters := map[Kind]Adapter{}
	for key, name := range map[ResourceKey]string{conn: "conn", managerKey: "manager", data: "data", session: "session", clone: "clone", route: "route"} {
		adapters[key.Kind] = &fakeAdapter{name: name, calls: calls, ensure: Observation{ObjectRef: ObjectRef{Name: name}, Health: HealthHealthy}}
	}
	manager := NewManager(store, adapters)
	records := []ResourceRecord{
		{Key: conn, Requires: []ResourceKey{managerKey}},
		{Key: route, Owner: &session, Requires: []ResourceKey{data, managerKey, clone}},
		{Key: clone, Owner: &session},
		{Key: managerKey},
		{Key: session, Owner: &conn},
		{Key: data, Owner: &conn},
	}

	if err := manager.EnsureGraph(context.Background(), records); err != nil {
		t.Fatal(err)
	}
	assertCallBefore(t, calls.entries, "ensure:manager", "ensure:conn")
	assertCallBefore(t, calls.entries, "ensure:conn", "ensure:data")
	assertCallBefore(t, calls.entries, "ensure:conn", "ensure:session")
	assertCallBefore(t, calls.entries, "ensure:session", "ensure:clone")
	assertCallBefore(t, calls.entries, "ensure:session", "ensure:route")
	assertCallBefore(t, calls.entries, "ensure:data", "ensure:route")
	assertCallBefore(t, calls.entries, "ensure:clone", "ensure:route")
	for _, record := range records {
		if got := store.state.Resources[record.Key]; got == nil || got.Phase != PhaseActive {
			t.Fatalf("resource %s=%+v", record.Key, got)
		}
	}
}

func assertCallBefore(t *testing.T, calls []string, before, after string) {
	t.Helper()
	beforeIndex, afterIndex := -1, -1
	for i, call := range calls {
		switch call {
		case before:
			beforeIndex = i
		case after:
			afterIndex = i
		}
	}
	if beforeIndex < 0 || afterIndex < 0 || beforeIndex > afterIndex {
		t.Fatalf("call order %v does not place %s before %s", calls, before, after)
	}
}

func TestEnsureGraphMarksRootCleanupPendingOnPartialFailure(t *testing.T) {
	store := newMemoryStore()
	root := ResourceKey{Kind: KindConnection, ID: "c"}
	child := ResourceKey{Kind: KindDataPlane, ID: "c"}
	childErr := errors.New("data plane wait failed")
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection: &fakeAdapter{ensure: Observation{ObjectRef: ObjectRef{Name: "connection"}}},
		KindDataPlane: &fakeAdapter{
			ensure:    Observation{ObjectRef: ObjectRef{Name: "tun0"}},
			ensureErr: childErr,
		},
	})

	err := manager.EnsureGraph(context.Background(), []ResourceRecord{{Key: root}, {Key: child, Owner: &root}})
	if !errors.Is(err, childErr) {
		t.Fatalf("EnsureGraph error=%v", err)
	}
	if got := store.state.Resources[root]; got == nil || got.Phase != PhaseCleanupPending || !strings.Contains(got.LastError, childErr.Error()) {
		t.Fatalf("root=%+v", got)
	}
	if got := store.state.Resources[child]; got == nil || got.Phase != PhaseCleanupPending || got.ObjectRef.Name != "tun0" {
		t.Fatalf("child=%+v", got)
	}
}

func TestEnsureGraphRetainsRootWhenSharedRequirementPartiallyFails(t *testing.T) {
	store := newMemoryStore()
	root := ResourceKey{Kind: KindConnection, ID: "c"}
	shared := ResourceKey{Kind: KindTrafficManager, ID: "m"}
	waitErr := errors.New("shared manager wait failed")
	sharedAdapter := &fakeAdapter{
		ensure:    Observation{ObjectRef: ObjectRef{Namespace: "kubevpn", Name: "manager"}},
		ensureErr: waitErr,
	}
	rootAdapter := &fakeAdapter{}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:     rootAdapter,
		KindTrafficManager: sharedAdapter,
	})
	records := []ResourceRecord{
		{Key: root, Requires: []ResourceKey{shared}, OperationID: "op-root"},
		{Key: shared, OperationID: "op-shared"},
	}

	err := manager.EnsureGraph(context.Background(), records)
	if !errors.Is(err, waitErr) {
		t.Fatalf("EnsureGraph error=%v", err)
	}
	got := store.state.Resources[root]
	if got == nil {
		t.Fatal("root was lost after partial shared dependency creation")
	}
	if got.Phase != PhaseCleanupPending || got.Health != HealthUnknown || got.LastError != waitErr.Error() {
		t.Fatalf("root=%+v", got)
	}
	if got.OperationID != "op-root" {
		t.Fatalf("root operation ID=%q", got.OperationID)
	}
	if shared := store.state.Resources[shared]; shared == nil || shared.Phase != PhaseCleanupPending || shared.ObjectRef.Name != "manager" {
		t.Fatalf("shared requirement=%+v", shared)
	}
	if rootAdapter.ensureCalls != 0 {
		t.Fatalf("root Ensure calls=%d, want 0", rootAdapter.ensureCalls)
	}
}

func TestEnsureGraphRetryKeepsIdentityAndDeduplicatesSideEffects(t *testing.T) {
	store := newMemoryStore()
	root := ResourceKey{Kind: KindConnection, ID: "c"}
	shared := ResourceKey{Kind: KindTrafficManager, ID: "m"}
	waitErr := errors.New("wait failed after create")
	operations := map[ResourceKey][]string{}
	creations := map[ResourceKey]int{}
	seenObjects := map[ResourceKey]bool{}
	recordSideEffect := func(record *ResourceRecord) {
		operations[record.Key] = append(operations[record.Key], record.OperationID)
		// Model the Adapter idempotency contract: retrying a stable resource
		// identity returns the existing object instead of creating another.
		if !seenObjects[record.Key] {
			seenObjects[record.Key] = true
			creations[record.Key]++
		}
	}
	sharedAdapter := &fakeAdapter{
		ensure:        Observation{ObjectRef: ObjectRef{Namespace: "kubevpn", Name: "manager"}, Health: HealthHealthy},
		ensureErrOnce: waitErr,
		onEnsure:      recordSideEffect,
	}
	rootAdapter := &fakeAdapter{
		ensure:   Observation{ObjectRef: ObjectRef{Name: "connection"}, Health: HealthHealthy},
		onEnsure: recordSideEffect,
	}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:     rootAdapter,
		KindTrafficManager: sharedAdapter,
	})
	records := []ResourceRecord{
		{Key: root, Requires: []ResourceKey{shared}, OperationID: "op-root"},
		{Key: shared, OperationID: "op-shared"},
	}

	if err := manager.EnsureGraph(context.Background(), records); !errors.Is(err, waitErr) {
		t.Fatalf("first EnsureGraph error=%v", err)
	}
	if got := store.state.Resources[root]; got == nil || got.Phase != PhaseCleanupPending {
		t.Fatalf("root after partial attempt=%+v", got)
	}
	if err := manager.EnsureGraph(context.Background(), records); err != nil {
		t.Fatalf("EnsureGraph retry failed: %v", err)
	}
	for _, key := range []ResourceKey{root, shared} {
		if got := store.state.Resources[key]; got == nil || got.Phase != PhaseActive {
			t.Fatalf("resource %s after retry=%+v", key, got)
		}
		if creations[key] != 1 {
			t.Fatalf("resource %s real creations=%d, want 1", key, creations[key])
		}
	}
	if sharedAdapter.ensureCalls != 2 || rootAdapter.ensureCalls != 1 {
		t.Fatalf("Ensure calls shared=%d root=%d", sharedAdapter.ensureCalls, rootAdapter.ensureCalls)
	}
	if !reflect.DeepEqual(operations[shared], []string{"op-shared", "op-shared"}) {
		t.Fatalf("shared operation IDs=%v", operations[shared])
	}
	if !reflect.DeepEqual(operations[root], []string{"op-root"}) {
		t.Fatalf("root operation IDs=%v", operations[root])
	}
}

func TestDeleteSkipsRemovedAndContinuesIndependentCleanup(t *testing.T) {
	store := newMemoryStore()
	root := ResourceKey{Kind: KindConnection, ID: "c"}
	failed := ResourceKey{Kind: KindSyncRoute, ID: "failed"}
	independent := ResourceKey{Kind: KindSyncClone, ID: "independent"}
	removed := ResourceKey{Kind: KindManagedSOCKS, ID: "removed"}
	store.put(ResourceRecord{Key: root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: failed, Owner: &root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: independent, Owner: &root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: removed, Owner: &root, Phase: PhaseRemoved})
	deleteErr := errors.New("session cleanup failed")
	failedAdapter := &fakeAdapter{deleteErr: deleteErr}
	independentAdapter := &fakeAdapter{}
	removedAdapter := &fakeAdapter{}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:   &fakeAdapter{},
		KindSyncRoute:    failedAdapter,
		KindSyncClone:    independentAdapter,
		KindManagedSOCKS: removedAdapter,
	})

	err := manager.Delete(context.Background(), root)
	if !errors.Is(err, deleteErr) {
		t.Fatalf("Delete error=%v", err)
	}
	if got := store.state.Resources[failed].Phase; got != PhaseCleanupPending {
		t.Fatalf("failed child phase=%s", got)
	}
	if got := store.state.Resources[independent].Phase; got != PhaseRemoved {
		t.Fatalf("independent child phase=%s", got)
	}
	if got := store.state.Resources[root].Phase; got != PhaseCleanupPending {
		t.Fatalf("root phase=%s", got)
	}
	if independentAdapter.deleteCalls != 1 || removedAdapter.deleteCalls != 0 {
		t.Fatalf("independent calls=%d removed calls=%d", independentAdapter.deleteCalls, removedAdapter.deleteCalls)
	}
}

func TestDeleteAggregatesIndependentFailures(t *testing.T) {
	store := newMemoryStore()
	root := ResourceKey{Kind: KindConnection, ID: "c"}
	failedRoute := ResourceKey{Kind: KindSyncRoute, ID: "route"}
	failedClone := ResourceKey{Kind: KindSyncClone, ID: "clone"}
	independent := ResourceKey{Kind: KindManagedSOCKS, ID: "socks"}
	store.put(ResourceRecord{Key: root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: failedRoute, Owner: &root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: failedClone, Owner: &root, Phase: PhaseActive})
	store.put(ResourceRecord{Key: independent, Owner: &root, Phase: PhaseActive})
	routeErr := errors.New("route cleanup failed")
	cloneErr := errors.New("clone cleanup failed")
	independentAdapter := &fakeAdapter{}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:   &fakeAdapter{},
		KindSyncRoute:    &fakeAdapter{deleteErr: routeErr},
		KindSyncClone:    &fakeAdapter{deleteErr: cloneErr},
		KindManagedSOCKS: independentAdapter,
	})

	err := manager.Delete(context.Background(), root)
	if !errors.Is(err, routeErr) || !errors.Is(err, cloneErr) {
		t.Fatalf("Delete error=%v, want both route and clone failures", err)
	}
	if got := store.state.Resources[independent].Phase; got != PhaseRemoved {
		t.Fatalf("independent child phase=%s", got)
	}
	if independentAdapter.deleteCalls != 1 {
		t.Fatalf("independent delete calls=%d", independentAdapter.deleteCalls)
	}
	if got := store.state.Resources[root].Phase; got != PhaseCleanupPending {
		t.Fatalf("root phase=%s", got)
	}
}

func TestDeleteRetryAndNotFoundConverge(t *testing.T) {
	store := newMemoryStore()
	key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	store.put(ResourceRecord{Key: key, Phase: PhaseActive, Health: HealthHealthy})
	deleteErr := errors.New("delete failed")
	adapter := &fakeAdapter{deleteErr: deleteErr}
	adapter.onDelete = func(_ *ResourceRecord) {
		if got := store.state.Resources[key].Phase; got != PhaseDeleting {
			t.Errorf("delete started in phase=%s", got)
		}
	}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	if err := manager.Delete(context.Background(), key); !errors.Is(err, deleteErr) {
		t.Fatalf("Delete error=%v", err)
	}
	if got := store.state.Resources[key]; got.Phase != PhaseCleanupPending || got.Health != HealthUnknown || got.LastError != deleteErr.Error() {
		t.Fatalf("failed delete record=%+v", got)
	}

	// Adapters translate Kubernetes NotFound to nil, so a successful retry is
	// indistinguishable from deleting an already-absent real object.
	adapter.deleteErr = nil
	if err := manager.Delete(context.Background(), key); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if got := store.state.Resources[key]; got.Phase != PhaseRemoved || got.LastError != "" {
		t.Fatalf("retried record=%+v", got)
	}
	if err := manager.Delete(context.Background(), key); err != nil {
		t.Fatalf("Removed retry failed: %v", err)
	}
	if adapter.deleteCalls != 2 {
		t.Fatalf("delete calls=%d, want 2", adapter.deleteCalls)
	}
	if err := manager.Delete(context.Background(), ResourceKey{Kind: KindSyncClone, ID: "missing"}); err != nil {
		t.Fatalf("missing resource delete failed: %v", err)
	}
}

func TestObserveIsPure(t *testing.T) {
	store := newMemoryStore()
	key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	original := ResourceRecord{
		Key:       key,
		ObjectRef: ObjectRef{Name: "stored"},
		Phase:     PhaseActive,
		Health:    HealthUnhealthy,
		Revision:  4,
	}
	store.put(original)
	store.state.StoreRevision = 11
	want := Observation{ObjectRef: ObjectRef{Name: "observed"}, Health: HealthHealthy, Revision: 9}
	adapter := &fakeAdapter{observed: want}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	got, err := manager.Observe(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("observation=%+v, want %+v", got, want)
	}
	if store.state.StoreRevision != 11 {
		t.Fatalf("Observe changed StoreRevision to %d", store.state.StoreRevision)
	}
	if !reflect.DeepEqual(*store.state.Resources[key], original) {
		t.Fatalf("Observe changed record: got %+v want %+v", *store.state.Resources[key], original)
	}
}

func TestRecoverDoesNotRecreateResourcesRemovedDuringRecovery(t *testing.T) {
	store := newMemoryStore()
	connection := ResourceKey{Kind: KindConnection, ID: "c"}
	dataPlane := ResourceKey{Kind: KindDataPlane, ID: "c"}
	store.put(ResourceRecord{Key: connection, Phase: PhaseCleanupPending, LastError: "previous cleanup failure"})
	store.put(ResourceRecord{
		Key:            dataPlane,
		Owner:          &connection,
		Phase:          PhaseActive,
		RecoveryPolicy: Recreate,
		OperationID:    "op-data",
	})
	dataAdapter := &fakeAdapter{ensure: Observation{ObjectRef: ObjectRef{Name: "recreated-tun"}, Health: HealthHealthy}}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection: &fakeAdapter{},
		KindDataPlane:  dataAdapter,
	})

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.state.Resources[connection]; got.Phase != PhaseRemoved {
		t.Fatalf("connection phase=%s", got.Phase)
	}
	if got := store.state.Resources[dataPlane]; got.Phase != PhaseRemoved {
		t.Fatalf("data plane was resurrected: %+v", got)
	}
	if dataAdapter.ensureCalls != 0 {
		t.Fatalf("data plane Ensure calls=%d, want 0", dataAdapter.ensureCalls)
	}
	if dataAdapter.deleteCalls != 1 {
		t.Fatalf("data plane Delete calls=%d, want 1", dataAdapter.deleteCalls)
	}
}

func TestRecoverRetriesCleanupPending(t *testing.T) {
	store := newMemoryStore()
	key := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	store.put(ResourceRecord{Key: key, Phase: PhaseCleanupPending, Health: HealthUnknown, LastError: "previous failure"})
	adapter := &fakeAdapter{}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if adapter.deleteCalls != 1 || adapter.ensureCalls != 0 || adapter.observeCalls != 0 {
		t.Fatalf("recovery calls=%+v", adapter)
	}
	if got := store.state.Resources[key]; got.Phase != PhaseRemoved || got.LastError != "" {
		t.Fatalf("recovered record=%+v", got)
	}
}

func TestRecoverRespectsRecoveryPolicies(t *testing.T) {
	store := newMemoryStore()
	recreateKey := ResourceKey{Kind: KindConnection, ID: "recreate"}
	observeKey := ResourceKey{Kind: KindSyncSession, ID: "observe"}
	ephemeralKey := ResourceKey{Kind: KindProcessSession, ID: "ephemeral"}
	store.put(ResourceRecord{Key: recreateKey, Phase: PhaseActive, RecoveryPolicy: Recreate})
	store.put(ResourceRecord{Key: observeKey, Phase: PhaseActive, Health: HealthUnhealthy, Revision: 8, RecoveryPolicy: ObserveOnly})
	store.put(ResourceRecord{Key: ephemeralKey, Phase: PhaseActive, RecoveryPolicy: Ephemeral})
	store.state.StoreRevision = 5
	recreateAdapter := &fakeAdapter{ensure: Observation{ObjectRef: ObjectRef{Name: "recreated"}, Health: HealthHealthy}}
	observeAdapter := &fakeAdapter{observed: Observation{ObjectRef: ObjectRef{Name: "observed"}, Health: HealthHealthy}}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:  recreateAdapter,
		KindSyncSession: observeAdapter,
	})

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if recreateAdapter.ensureCalls != 1 || recreateAdapter.observeCalls != 0 || recreateAdapter.deleteCalls != 0 {
		t.Fatalf("Recreate calls=%+v", recreateAdapter)
	}
	if observeAdapter.observeCalls != 1 || observeAdapter.ensureCalls != 0 || observeAdapter.deleteCalls != 0 {
		t.Fatalf("ObserveOnly calls=%+v", observeAdapter)
	}
	if got := store.state.Resources[recreateKey]; got.Phase != PhaseActive || got.Health != HealthHealthy || got.ObjectRef.Name != "recreated" {
		t.Fatalf("recreated record=%+v", got)
	}
	if got := store.state.Resources[observeKey]; got.Health != HealthUnhealthy || got.Revision != 8 || !got.ObjectRef.IsZero() {
		t.Fatalf("ObserveOnly persisted observation: %+v", got)
	}
	if got := store.state.Resources[ephemeralKey]; got.Phase != PhaseActive {
		t.Fatalf("Ephemeral record=%+v", got)
	}
	if store.state.StoreRevision != 7 {
		t.Fatalf("StoreRevision=%d, want only two Recreate writes", store.state.StoreRevision)
	}
}

func TestSetCurrentConnectionAndSnapshot(t *testing.T) {
	store := newMemoryStore()
	active := ResourceKey{Kind: KindConnection, ID: "active"}
	removed := ResourceKey{Kind: KindConnection, ID: "removed"}
	store.put(ResourceRecord{Key: active, Phase: PhaseActive})
	store.put(ResourceRecord{Key: removed, Phase: PhaseRemoved})
	manager := NewManager(store, nil)

	if err := manager.SetCurrentConnection(active.ID); err != nil {
		t.Fatal(err)
	}
	if store.state.CurrentConnectionID != active.ID {
		t.Fatalf("current connection=%q", store.state.CurrentConnectionID)
	}
	revision := store.state.StoreRevision
	if err := manager.SetCurrentConnection("missing"); err == nil {
		t.Fatal("missing connection accepted")
	}
	if err := manager.SetCurrentConnection(removed.ID); err == nil {
		t.Fatal("Removed connection accepted")
	}
	if store.state.CurrentConnectionID != active.ID || store.state.StoreRevision != revision {
		t.Fatalf("failed selection mutated state: current=%q revision=%d", store.state.CurrentConnectionID, store.state.StoreRevision)
	}

	snapshot := manager.Snapshot()
	snapshot.Resources[active].Phase = PhaseRemoved
	if store.state.Resources[active].Phase != PhaseActive {
		t.Fatal("Snapshot aliases stored state")
	}
	if err := manager.SetCurrentConnection(""); err != nil {
		t.Fatal(err)
	}
	if store.state.CurrentConnectionID != "" {
		t.Fatalf("current connection was not cleared: %q", store.state.CurrentConnectionID)
	}
}
