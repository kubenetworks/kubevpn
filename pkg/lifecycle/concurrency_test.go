package lifecycle

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const concurrencyTestTimeout = 5 * time.Second

type concurrencyStore struct {
	mu      sync.RWMutex
	state   State
	changed chan struct{}
}

func newConcurrencyStore(t *testing.T, records ...ResourceRecord) *concurrencyStore {
	t.Helper()
	state := NewState()
	for i := range records {
		record := records[i]
		state.Resources[record.Key] = &record
	}
	if err := ValidateState(state); err != nil {
		t.Fatal(err)
	}
	return &concurrencyStore{state: state, changed: make(chan struct{})}
}

func (s *concurrencyStore) Snapshot() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Clone()
}

func (s *concurrencyStore) Update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	next.StoreRevision = s.state.StoreRevision + 1
	if err := ValidateState(next); err != nil {
		return err
	}
	s.state = next
	close(s.changed)
	s.changed = make(chan struct{})
	return nil
}

func (s *concurrencyStore) waitPhase(key ResourceKey, phase Phase) bool {
	timer := time.NewTimer(concurrencyTestTimeout)
	defer timer.Stop()
	for {
		s.mu.RLock()
		record := s.state.Resources[key]
		matches := record != nil && record.Phase == phase
		changed := s.changed
		s.mu.RUnlock()
		if matches {
			return true
		}
		select {
		case <-changed:
		case <-timer.C:
			return false
		}
	}
}

type concurrentAdapter struct {
	ensureStarted  chan ResourceKey
	releaseEnsure  chan struct{}
	deleteStarted  chan ResourceKey
	releaseDelete  chan struct{}
	ensureHook     func(*ResourceRecord)
	deleteHook     func(*ResourceRecord)
	observeStarted chan ResourceKey
	releaseObserve chan struct{}
	observeErr     error

	mu              sync.Mutex
	ensureCalls     map[ResourceKey]int
	deleteCalls     map[ResourceKey]int
	activeEnsure    int
	maxActiveEnsure int
}

func (a *concurrentAdapter) Ensure(_ context.Context, record *ResourceRecord) (Observation, error) {
	a.mu.Lock()
	if a.ensureCalls == nil {
		a.ensureCalls = map[ResourceKey]int{}
	}
	a.ensureCalls[record.Key]++
	a.activeEnsure++
	if a.activeEnsure > a.maxActiveEnsure {
		a.maxActiveEnsure = a.activeEnsure
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.activeEnsure--
		a.mu.Unlock()
	}()
	if a.ensureStarted != nil {
		a.ensureStarted <- record.Key
	}
	if a.releaseEnsure != nil {
		<-a.releaseEnsure
	}
	if a.ensureHook != nil {
		a.ensureHook(record)
	}
	return Observation{ObjectRef: ObjectRef{Name: record.Key.ID}, Health: HealthHealthy}, nil
}

func (a *concurrentAdapter) Delete(_ context.Context, record *ResourceRecord) error {
	a.mu.Lock()
	if a.deleteCalls == nil {
		a.deleteCalls = map[ResourceKey]int{}
	}
	a.deleteCalls[record.Key]++
	a.mu.Unlock()
	if a.deleteStarted != nil {
		a.deleteStarted <- record.Key
	}
	if a.releaseDelete != nil {
		<-a.releaseDelete
	}
	if a.deleteHook != nil {
		a.deleteHook(record)
	}
	return nil
}

func (a *concurrentAdapter) Observe(_ context.Context, record *ResourceRecord) (Observation, error) {
	if a.observeStarted != nil {
		a.observeStarted <- record.Key
	}
	if a.releaseObserve != nil {
		<-a.releaseObserve
	}
	return Observation{}, a.observeErr
}

func (a *concurrentAdapter) calls(key ResourceKey) (ensure, delete int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ensureCalls[key], a.deleteCalls[key]
}

func (a *concurrentAdapter) ensureConcurrency() (active, maximum int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeEnsure, a.maxActiveEnsure
}

func receiveResourceKey(t *testing.T, ch <-chan ResourceKey) ResourceKey {
	t.Helper()
	select {
	case key := <-ch:
		return key
	case <-time.After(concurrencyTestTimeout):
		t.Fatal("timed out waiting for adapter admission")
		return ResourceKey{}
	}
}

func receiveOperationResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(concurrencyTestTimeout):
		t.Fatal("timed out waiting for lifecycle operation")
		return nil
	}
}

func TestConcurrentDisconnectRejectsNewChildAndJoinsStartedEnsure(t *testing.T) {
	connection := ResourceKey{Kind: KindConnection, ID: "conn"}
	first := ResourceKey{Kind: KindSyncSession, ID: "first"}
	second := ResourceKey{Kind: KindSyncSession, ID: "second"}
	store := newConcurrencyStore(t, ResourceRecord{Key: connection, Phase: PhaseActive})
	started := make(chan ResourceKey, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	syncAdapter := &concurrentAdapter{ensureStarted: started, releaseEnsure: release}
	manager := NewManager(store, map[Kind]Adapter{
		KindConnection:  &concurrentAdapter{},
		KindSyncSession: syncAdapter,
	})

	firstDone := make(chan error, 1)
	go func() {
		_, err := manager.Ensure(context.Background(), ResourceRecord{Key: first, Owner: &connection})
		firstDone <- err
	}()
	if got := receiveResourceKey(t, started); got != first {
		t.Fatalf("first admitted resource=%s, want %s", got, first)
	}
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- manager.Delete(context.Background(), connection) }()
	if !store.waitPhase(connection, PhaseDeleting) {
		unblock()
		_ = receiveOperationResult(t, firstDone)
		_ = receiveOperationResult(t, deleteDone)
		t.Fatal("disconnect did not publish Deleting while an admitted child was still running")
	}

	if _, err := manager.Ensure(context.Background(), ResourceRecord{Key: second, Owner: &connection}); !errors.Is(err, ErrParentDeleting) {
		unblock()
		_ = receiveOperationResult(t, firstDone)
		_ = receiveOperationResult(t, deleteDone)
		t.Fatalf("new child Ensure error=%v, want ErrParentDeleting", err)
	}
	select {
	case err := <-deleteDone:
		t.Fatalf("disconnect returned before joining the admitted child: %v", err)
	default:
	}

	unblock()
	if err := receiveOperationResult(t, firstDone); err != nil {
		t.Fatalf("admitted Ensure failed: %v", err)
	}
	if err := receiveOperationResult(t, deleteDone); err != nil {
		t.Fatalf("disconnect failed: %v", err)
	}
	snapshot := store.Snapshot()
	if snapshot.Resources[connection].Phase != PhaseRemoved || snapshot.Resources[first].Phase != PhaseRemoved {
		t.Fatalf("joined graph was not deleted: connection=%+v child=%+v", snapshot.Resources[connection], snapshot.Resources[first])
	}
	if ensure, _ := syncAdapter.calls(second); ensure != 0 {
		t.Fatalf("rejected child reached adapter %d times", ensure)
	}
}

func TestConcurrentDisconnectPublishesDeletingBeforeBlockedConnectionObserve(t *testing.T) {
	connection := ResourceKey{Kind: KindConnection, ID: "conn"}
	store := newConcurrencyStore(t, ResourceRecord{Key: connection, Phase: PhaseActive})
	started := make(chan ResourceKey, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	adapter := &concurrentAdapter{observeStarted: started, releaseObserve: release}
	manager := NewManager(store, map[Kind]Adapter{KindConnection: adapter})

	observeDone := make(chan error, 1)
	go func() {
		_, err := manager.Observe(context.Background(), connection)
		observeDone <- err
	}()
	if got := receiveResourceKey(t, started); got != connection {
		t.Fatalf("observed resource=%s, want %s", got, connection)
	}
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- manager.Delete(context.Background(), connection) }()
	if !store.waitPhase(connection, PhaseDeleting) {
		unblock()
		_ = receiveOperationResult(t, observeDone)
		_ = receiveOperationResult(t, deleteDone)
		t.Fatal("disconnect waited for the Connection ResourceKey before publishing Deleting")
	}
	select {
	case err := <-deleteDone:
		t.Fatalf("disconnect returned before the blocked Observe was released: %v", err)
	default:
	}

	unblock()
	if err := receiveOperationResult(t, observeDone); err != nil {
		t.Fatalf("admitted Observe failed: %v", err)
	}
	if err := receiveOperationResult(t, deleteDone); err != nil {
		t.Fatalf("disconnect failed: %v", err)
	}
	if got := store.Snapshot().Resources[connection]; got.Phase != PhaseRemoved {
		t.Fatalf("connection phase=%s, want Removed", got.Phase)
	}
}

func TestConcurrentDeleteJoinsObserveWaitingForRootKey(t *testing.T) {
	connection := ResourceKey{Kind: KindConnection, ID: "conn"}
	store := newConcurrencyStore(t, ResourceRecord{Key: connection, Phase: PhaseActive})
	deleteStarted := make(chan ResourceKey, 1)
	releaseDelete := make(chan struct{})
	var releaseDeleteOnce sync.Once
	unblockDelete := func() { releaseDeleteOnce.Do(func() { close(releaseDelete) }) }
	defer unblockDelete()
	adapter := &concurrentAdapter{deleteStarted: deleteStarted, releaseDelete: releaseDelete}
	manager := NewManager(store, map[Kind]Adapter{KindConnection: adapter})
	contended := make(chan ResourceKey, 1)
	manager.resources.contended = contended
	observeAtRootKey := make(chan struct{})
	allowRootKey := make(chan struct{})
	var pauseFirst atomic.Bool
	pauseFirst.Store(true)
	manager.resources.beforeLock = func(key ResourceKey) {
		if key == connection && pauseFirst.CompareAndSwap(true, false) {
			close(observeAtRootKey)
			<-allowRootKey
		}
	}

	observeDone := make(chan error, 1)
	go func() {
		_, err := manager.Observe(context.Background(), connection)
		observeDone <- err
	}()
	select {
	case <-observeAtRootKey:
	case <-time.After(concurrencyTestTimeout):
		t.Fatal("Observe did not reach the pre-root-key handshake")
	}
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- manager.Delete(context.Background(), connection) }()
	if !store.waitPhase(connection, PhaseDeleting) {
		close(allowRootKey)
		_ = receiveOperationResult(t, observeDone)
		_ = receiveOperationResult(t, deleteDone)
		t.Fatal("Connection Delete did not publish Deleting")
	}

	close(allowRootKey)
	select {
	case err := <-observeDone:
		if err != nil {
			t.Fatalf("admitted Observe failed: %v", err)
		}
	case <-contended:
		// Broken ordering: Delete owns the root key and waits for Observe's
		// read admission, while Observe now waits for that root key. Unlock the
		// test mutex once solely to join the deliberately deadlocked old code.
		manager.resources.mu.Lock()
		rootLock := manager.resources.locks[connection]
		manager.resources.mu.Unlock()
		rootLock.Unlock()
		_ = receiveOperationResult(t, observeDone)
		receiveResourceKey(t, deleteStarted)
		// Keep the mutex locked on Delete's behalf until its deferred Unlock.
		rootLock.Lock()
		unblockDelete()
		_ = receiveOperationResult(t, deleteDone)
		t.Fatal("Connection Delete deadlocked with an admitted Observe waiting for the root key")
	case <-time.After(concurrencyTestTimeout):
		t.Fatal("Observe and Delete did not reach a bounded outcome")
	}
	receiveResourceKey(t, deleteStarted)
	unblockDelete()
	if err := receiveOperationResult(t, deleteDone); err != nil {
		t.Fatalf("Connection Delete failed: %v", err)
	}
	if got := store.Snapshot().Resources[connection]; got.Phase != PhaseRemoved {
		t.Fatalf("connection phase=%s, want Removed", got.Phase)
	}
}

func TestConcurrentNestedTerminalAncestorRejectsPersistedCloneEnsure(t *testing.T) {
	for _, phase := range []Phase{PhaseDeleting, PhaseCleanupPending, PhaseRemoved} {
		t.Run(string(phase), func(t *testing.T) {
			connection := ResourceKey{Kind: KindConnection, ID: "conn"}
			session := ResourceKey{Kind: KindSyncSession, ID: "session"}
			clone := ResourceKey{Kind: KindSyncClone, ID: "clone"}
			store := newConcurrencyStore(t,
				ResourceRecord{Key: connection, Phase: phase},
				ResourceRecord{Key: session, Owner: &connection, Phase: PhaseActive},
				ResourceRecord{Key: clone, Owner: &session, Phase: PhaseActive},
			)
			adapter := &concurrentAdapter{}
			// A fresh Manager has no in-memory gate history. Persisted terminal
			// ancestors must therefore be checked after admission and key locking.
			manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

			_, err := manager.Ensure(context.Background(), ResourceRecord{Key: clone, Owner: &session})
			if !errors.Is(err, ErrParentDeleting) {
				t.Fatalf("Ensure error=%v, want ErrParentDeleting for ancestor phase %s", err, phase)
			}
			if ensure, _ := adapter.calls(clone); ensure != 0 {
				t.Fatalf("terminal ancestor phase %s allowed %d clone adapter calls", phase, ensure)
			}
		})
	}
}

func TestConcurrentDifferentConnectionsEnsureInParallel(t *testing.T) {
	connectionA := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	connectionB := ResourceKey{Kind: KindConnection, ID: "conn-b"}
	keyA := ResourceKey{Kind: KindSyncSession, ID: "session-a"}
	keyB := ResourceKey{Kind: KindSyncSession, ID: "session-b"}
	store := newConcurrencyStore(t,
		ResourceRecord{Key: connectionA, Phase: PhaseActive},
		ResourceRecord{Key: connectionB, Phase: PhaseActive},
	)
	started := make(chan ResourceKey, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	adapter := &concurrentAdapter{ensureStarted: started, releaseEnsure: release}
	manager := NewManager(store, map[Kind]Adapter{KindSyncSession: adapter})

	done := make(chan error, 2)
	go func() {
		_, err := manager.Ensure(context.Background(), ResourceRecord{Key: keyA, Owner: &connectionA})
		done <- err
	}()
	go func() {
		_, err := manager.Ensure(context.Background(), ResourceRecord{Key: keyB, Owner: &connectionB})
		done <- err
	}()
	seen := map[ResourceKey]bool{}
	for len(seen) < 2 {
		select {
		case key := <-started:
			seen[key] = true
		case <-time.After(concurrencyTestTimeout):
			unblock()
			_ = receiveOperationResult(t, done)
			_ = receiveOperationResult(t, done)
			t.Fatalf("only %d Connections entered their adapters; independent operations were serialized", len(seen))
		}
	}
	unblock()
	for range 2 {
		if err := receiveOperationResult(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if !seen[keyA] || !seen[keyB] {
		t.Fatalf("admitted resources=%v, want both Connections", seen)
	}
}

func TestConcurrentEnsureGraphsForDifferentConnectionsRunInParallel(t *testing.T) {
	connectionA := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	connectionB := ResourceKey{Kind: KindConnection, ID: "conn-b"}
	sessionA := ResourceKey{Kind: KindSyncSession, ID: "session-a"}
	sessionB := ResourceKey{Kind: KindSyncSession, ID: "session-b"}
	cloneA := ResourceKey{Kind: KindSyncClone, ID: "session-a"}
	cloneB := ResourceKey{Kind: KindSyncClone, ID: "session-b"}
	store := newConcurrencyStore(t,
		ResourceRecord{Key: connectionA, Phase: PhaseActive},
		ResourceRecord{Key: connectionB, Phase: PhaseActive},
	)
	started := make(chan ResourceKey, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	cloneAdapter := &concurrentAdapter{ensureStarted: started, releaseEnsure: release}
	manager := NewManager(store, map[Kind]Adapter{
		KindSyncSession: &concurrentAdapter{},
		KindSyncClone:   cloneAdapter,
	})

	done := make(chan error, 2)
	go func() {
		done <- manager.EnsureGraph(context.Background(), []ResourceRecord{
			{Key: sessionA, Owner: &connectionA},
			{Key: cloneA, Owner: &sessionA},
		})
	}()
	go func() {
		done <- manager.EnsureGraph(context.Background(), []ResourceRecord{
			{Key: sessionB, Owner: &connectionB},
			{Key: cloneB, Owner: &sessionB},
		})
	}()
	seen := map[ResourceKey]bool{}
	for len(seen) < 2 {
		select {
		case key := <-started:
			seen[key] = true
		case <-time.After(concurrencyTestTimeout):
			unblock()
			_ = receiveOperationResult(t, done)
			_ = receiveOperationResult(t, done)
			t.Fatalf("graph-wide serialization admitted only %v", seen)
		}
	}
	unblock()
	for range 2 {
		if err := receiveOperationResult(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if !seen[cloneA] || !seen[cloneB] {
		t.Fatalf("admitted clones=%v, want both graphs", seen)
	}
}

func TestConcurrentSameResourceEnsureSerializes(t *testing.T) {
	connection := ResourceKey{Kind: KindConnection, ID: "conn"}
	key := ResourceKey{Kind: KindSyncSession, ID: "shared"}
	store := newConcurrencyStore(t, ResourceRecord{Key: connection, Phase: PhaseActive})
	started := make(chan ResourceKey, 2)
	release := make(chan struct{})
	contended := make(chan ResourceKey, 1)
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	adapter := &concurrentAdapter{ensureStarted: started, releaseEnsure: release}
	manager := NewManager(store, map[Kind]Adapter{KindSyncSession: adapter})
	manager.resources.contended = contended

	firstDone := make(chan error, 1)
	go func() {
		_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, Owner: &connection})
		firstDone <- err
	}()
	receiveResourceKey(t, started)
	secondDone := make(chan error, 1)
	go func() {
		_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, Owner: &connection})
		secondDone <- err
	}()
	// The second operation must reach actual mutex contention while the first
	// adapter is blocked. A delayed goroutine therefore cannot false-pass.
	select {
	case got := <-contended:
		if got != key {
			t.Fatalf("contended resource=%s, want %s", got, key)
		}
	case <-time.After(concurrencyTestTimeout):
		unblock()
		_ = receiveOperationResult(t, firstDone)
		_ = receiveOperationResult(t, secondDone)
		t.Fatal("second same-key Ensure never reached ResourceKey contention")
	}
	if active, maximum := adapter.ensureConcurrency(); active != 1 || maximum != 1 {
		t.Fatalf("same-key adapter concurrency active=%d max=%d, want one", active, maximum)
	}
	unblock()
	if err := receiveOperationResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
	if err := receiveOperationResult(t, secondDone); err != nil {
		t.Fatal(err)
	}
	receiveResourceKey(t, started)
	if ensure, _ := adapter.calls(key); ensure != 2 {
		t.Fatalf("same ResourceKey Ensure calls=%d, want two serialized calls", ensure)
	}
	if _, maximum := adapter.ensureConcurrency(); maximum != 1 {
		t.Fatalf("same ResourceKey max adapter concurrency=%d, want one", maximum)
	}
}

type beforeFirstUpdateStore struct {
	Store
	once   sync.Once
	before func()
}

func (s *beforeFirstUpdateStore) Update(fn func(*State) error) error {
	s.once.Do(s.before)
	return s.Store.Update(fn)
}

func TestConcurrentStaleEnsureIntentDoesNotOverwriteNewerRevision(t *testing.T) {
	key := ResourceKey{Kind: KindSyncClone, ID: "clone"}
	base := newConcurrencyStore(t, ResourceRecord{Key: key, Phase: PhaseActive, Health: HealthHealthy, Revision: 4})
	store := &beforeFirstUpdateStore{Store: base}
	store.before = func() {
		if err := base.Update(func(state *State) error {
			current := state.Resources[key]
			current.Health = HealthUnhealthy
			current.LastError = "committed before Creating"
			current.Revision++
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	adapter := &concurrentAdapter{}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, Revision: 4})
	if !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("stale Ensure intent error=%v, want ErrResourceConflict", err)
	}
	if ensure, _ := adapter.calls(key); ensure != 0 {
		t.Fatalf("stale Ensure intent reached adapter %d times", ensure)
	}
	got := base.Snapshot().Resources[key]
	if got.Phase != PhaseActive || got.Health != HealthUnhealthy || got.LastError != "committed before Creating" || got.Revision != 5 {
		t.Fatalf("stale Creating intent overwrote newer state: %+v", got)
	}
}

func TestConcurrentStaleEnsureWritebackReturnsResourceConflict(t *testing.T) {
	key := ResourceKey{Kind: KindSyncClone, ID: "clone"}
	store := newConcurrencyStore(t, ResourceRecord{Key: key, Phase: PhaseActive, Health: HealthHealthy, Revision: 4})
	adapter := &concurrentAdapter{}
	adapter.ensureHook = func(_ *ResourceRecord) {
		if err := store.Update(func(state *State) error {
			current := state.Resources[key]
			current.Health = HealthUnhealthy
			current.LastError = "newer observation"
			current.Revision++
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	_, err := manager.Ensure(context.Background(), ResourceRecord{Key: key, Revision: 4})
	if !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("stale Ensure writeback error=%v, want ErrResourceConflict", err)
	}
	got := store.Snapshot().Resources[key]
	if got.Phase != PhaseCreating || got.Health != HealthUnhealthy || got.LastError != "newer observation" || got.Revision != 6 {
		t.Fatalf("stale Ensure overwrote newer state: %+v", got)
	}
}

func TestConcurrentStaleDeleteWritebackReturnsResourceConflict(t *testing.T) {
	key := ResourceKey{Kind: KindSyncClone, ID: "clone"}
	store := newConcurrencyStore(t, ResourceRecord{Key: key, Phase: PhaseActive, Health: HealthHealthy, Revision: 4})
	adapter := &concurrentAdapter{}
	adapter.deleteHook = func(_ *ResourceRecord) {
		if err := store.Update(func(state *State) error {
			current := state.Resources[key]
			current.Health = HealthUnhealthy
			current.LastError = "newer deletion state"
			current.Revision++
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	manager := NewManager(store, map[Kind]Adapter{KindSyncClone: adapter})

	err := manager.Delete(context.Background(), key)
	if !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("stale Delete writeback error=%v, want ErrResourceConflict", err)
	}
	got := store.Snapshot().Resources[key]
	if got.Phase != PhaseDeleting || got.Health != HealthUnhealthy || got.LastError != "newer deletion state" || got.Revision != 6 {
		t.Fatalf("stale Delete overwrote newer state: %+v", got)
	}
}

func TestRecoveryObserveOnlyFailureMarksUnhealthyWithoutDeletion(t *testing.T) {
	key := ResourceKey{Kind: KindSyncSession, ID: "session"}
	store := newConcurrencyStore(t, ResourceRecord{
		Key: key, Phase: PhaseActive, Health: HealthHealthy, Revision: 2, RecoveryPolicy: ObserveOnly,
	})
	observeErr := errors.New("observation failed")
	adapter := &concurrentAdapter{observeErr: observeErr}
	manager := NewManager(store, map[Kind]Adapter{KindSyncSession: adapter})

	if err := manager.Recover(context.Background()); !errors.Is(err, observeErr) {
		t.Fatalf("Recover error=%v, want observation failure", err)
	}
	got := store.Snapshot().Resources[key]
	if got.Phase != PhaseActive || got.Health != HealthUnhealthy || got.LastError != observeErr.Error() {
		t.Fatalf("ObserveOnly failure state=%+v", got)
	}
	if _, calls := adapter.calls(key); calls != 0 {
		t.Fatalf("ObserveOnly failure triggered %d deletions", calls)
	}
}
