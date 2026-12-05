package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
)

// keyedMutex serializes adapter operations for one stable resource identity.
// Map bookkeeping is released before waiting on the resource lock.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[ResourceKey]*sync.Mutex
	// beforeLock and contended provide deterministic lock-boundary handshakes
	// for concurrency tests without changing production lock semantics.
	beforeLock func(ResourceKey)
	contended  chan<- ResourceKey
}

func (m *keyedMutex) lock(key ResourceKey) *sync.Mutex {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[ResourceKey]*sync.Mutex{}
	}
	lock := m.locks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		m.locks[key] = lock
	}
	m.mu.Unlock()
	if m.beforeLock != nil {
		m.beforeLock(key)
	}
	if !lock.TryLock() {
		if m.contended != nil {
			m.contended <- key
		}
		lock.Lock()
	}
	return lock
}

// connectionGate separates admission from joining. Closing admission is
// immediate, while the write lock waits for every previously admitted reader.
type connectionGate struct {
	admission  sync.Mutex
	exclusive  sync.Mutex
	operations sync.RWMutex
	deleting   bool
}

func (g *connectionGate) acquireRead() bool {
	g.admission.Lock()
	defer g.admission.Unlock()
	if g.deleting {
		return false
	}
	// A writer sets deleting under admission before waiting for operations, so
	// this RLock cannot queue behind a writer while admission is still open.
	g.operations.RLock()
	return true
}

func (g *connectionGate) beginExclusive() {
	g.exclusive.Lock()
	g.admission.Lock()
	g.deleting = true
	g.admission.Unlock()
}

func (g *connectionGate) syncAdmission(record *ResourceRecord) {
	g.admission.Lock()
	g.deleting = record != nil && (record.Phase == PhaseDeleting || record.Phase == PhaseCleanupPending || record.Phase == PhaseRemoved)
	g.admission.Unlock()
}

// Manager coordinates lifecycle state transitions and adapter side effects.
// Connection gates admit or join operations; ResourceKey locks serialize only
// the affected graph/resource. Store transactions never contain adapter calls.
type Manager struct {
	store    Store
	adapters map[Kind]Adapter

	resources keyedMutex
	gatesMu   sync.Mutex
	gates     map[ResourceKey]*connectionGate
}

func NewManager(store Store, adapters map[Kind]Adapter) *Manager {
	return &Manager{store: store, adapters: adapters}
}

func (m *Manager) Snapshot() State {
	return m.store.Snapshot()
}

func (m *Manager) gateFor(record ResourceRecord) *connectionGate {
	if record.Key.Kind == KindConnection {
		return m.connectionGate(record.Key)
	}
	return m.connectionGateFor(record, m.store.Snapshot())
}

func (m *Manager) connectionGateFor(record ResourceRecord, snapshot State) *connectionGate {
	visited := map[ResourceKey]struct{}{}
	for {
		if record.Key.Kind == KindConnection {
			return m.connectionGate(record.Key)
		}
		if record.Owner == nil {
			return nil
		}
		owner := *record.Owner
		if _, ok := visited[owner]; ok {
			return nil
		}
		visited[owner] = struct{}{}
		if owner.Kind == KindConnection {
			return m.connectionGate(owner)
		}
		parent := snapshot.Resources[owner]
		if parent == nil {
			return nil
		}
		record = *parent
	}
}

func (m *Manager) connectionGate(key ResourceKey) *connectionGate {
	m.gatesMu.Lock()
	defer m.gatesMu.Unlock()
	if m.gates == nil {
		m.gates = map[ResourceKey]*connectionGate{}
	}
	gate := m.gates[key]
	if gate == nil {
		gate = &connectionGate{}
		m.gates[key] = gate
	}
	return gate
}

// Observe reads real state without persisting the returned observation.
func (m *Manager) Observe(ctx context.Context, key ResourceKey) (Observation, error) {
	snapshot := m.store.Snapshot()
	record := snapshot.Resources[key]
	if record == nil {
		return Observation{}, fmt.Errorf("resource %s not found", key.String())
	}
	if gate := m.connectionGateFor(*record, snapshot); gate != nil {
		if !gate.acquireRead() {
			return Observation{}, ErrParentDeleting
		}
		defer gate.operations.RUnlock()
	}
	lock := m.resources.lock(key)
	defer lock.Unlock()
	// Re-read the record and its complete ancestry from one fresh snapshot after
	// admission and ResourceKey serialization.
	snapshot = m.store.Snapshot()
	record = snapshot.Resources[key]
	if record == nil || record.Phase == PhaseRemoved {
		return Observation{}, fmt.Errorf("resource %s not found", key.String())
	}
	if err := checkParentAdmissionFromSnapshot(snapshot, *record); err != nil {
		return Observation{}, err
	}
	adapter, err := m.adapter(key.Kind)
	if err != nil {
		return Observation{}, err
	}
	return adapter.Observe(ctx, record)
}

// Ensure commits Creating before invoking the adapter. A failed Ensure retains
// a non-zero ObjectRef as CleanupPending so a later Delete can finish cleanup.
func (m *Manager) Ensure(ctx context.Context, record ResourceRecord) (Observation, error) {
	gate := m.gateFor(record)
	if record.Key.Kind == KindConnection {
		gate.beginExclusive()
		gate.operations.Lock()
		defer func() {
			gate.syncAdmission(m.store.Snapshot().Resources[record.Key])
			gate.operations.Unlock()
			gate.exclusive.Unlock()
		}()
	} else if gate != nil {
		if !gate.acquireRead() {
			return Observation{}, ErrParentDeleting
		}
		defer gate.operations.RUnlock()
	}
	return m.ensure(ctx, record, nil)
}

// ensure performs one resource operation. lockedRoot is held by the enclosing
// graph operation and must not be acquired recursively.
func (m *Manager) ensure(ctx context.Context, record ResourceRecord, lockedRoot *ResourceKey) (Observation, error) {
	if err := m.checkParentAdmission(record); err != nil {
		return Observation{}, err
	}
	adapter, err := m.adapter(record.Key.Kind)
	if err != nil {
		return Observation{}, err
	}
	if lockedRoot == nil || *lockedRoot != record.Key {
		lock := m.resources.lock(record.Key)
		defer lock.Unlock()
	}
	// Admission is checked again after waiting for the ResourceKey lock. The
	// record and every ancestor come from one fresh Store snapshot.
	snapshot := m.store.Snapshot()
	if err := checkParentAdmissionFromSnapshot(snapshot, record); err != nil {
		return Observation{}, err
	}
	current := snapshot.Resources[record.Key]
	currentExists := current != nil
	var currentRevision uint64
	if current != nil {
		currentRevision = current.Revision
		record.Revision = current.Revision
		if record.OperationID == "" {
			record.OperationID = current.OperationID
		}
	}
	if record.OperationID == "" {
		record.OperationID = uuid.NewString()
	}
	record.Phase = PhaseCreating
	record.Health = HealthUnknown
	record.Revision++
	if err := m.store.Update(func(s *State) error {
		stored := s.Resources[record.Key]
		if currentExists && (stored == nil || stored.Revision != currentRevision) || !currentExists && stored != nil {
			return fmt.Errorf("write Creating for %s from revision %d: %w", record.Key.String(), currentRevision, ErrResourceConflict)
		}
		recordCopy := record
		s.Resources[record.Key] = &recordCopy
		return nil
	}); err != nil {
		return Observation{}, err
	}
	writeRevision := record.Revision

	observation, ensureErr := adapter.Ensure(ctx, &record)
	updateErr := m.store.Update(func(s *State) error {
		current := s.Resources[record.Key]
		if current == nil || current.Revision != writeRevision {
			return fmt.Errorf("write %s at revision %d: %w", record.Key.String(), writeRevision, ErrResourceConflict)
		}
		if observation.ObjectRef.IsZero() && ensureErr != nil {
			delete(s.Resources, record.Key)
			return nil
		}
		current.ObjectRef = observation.ObjectRef
		current.Revision++
		if ensureErr != nil {
			current.Phase = PhaseCleanupPending
			current.Health = HealthUnknown
			current.LastError = ensureErr.Error()
			return nil
		}
		current.Phase = PhaseActive
		current.Health = observation.Health
		current.LastError = ""
		return nil
	})
	return observation, errors.Join(ensureErr, updateErr)
}

func (m *Manager) checkParentAdmission(record ResourceRecord) error {
	return checkParentAdmissionFromSnapshot(m.store.Snapshot(), record)
}

func checkParentAdmissionFromSnapshot(snapshot State, record ResourceRecord) error {
	visited := map[ResourceKey]struct{}{record.Key: {}}
	for record.Owner != nil {
		owner := *record.Owner
		if _, ok := visited[owner]; ok {
			return ErrParentDeleting
		}
		visited[owner] = struct{}{}
		parent := snapshot.Resources[owner]
		if parent == nil {
			return nil
		}
		if parent.Phase == PhaseDeleting || parent.Phase == PhaseCleanupPending || parent.Phase == PhaseRemoved {
			return ErrParentDeleting
		}
		record = *parent
	}
	return nil
}

// EnsureGraph creates every supplied resource in Owner/Requires dependency
// order, including shared requirements outside the root's ownership subtree.
// Adapters must deduplicate retries by stable ResourceKey and OperationID,
// adopting or returning the existing object instead of creating a duplicate.
func (m *Manager) EnsureGraph(ctx context.Context, records []ResourceRecord) error {
	if len(records) == 0 {
		return nil
	}
	combined := m.store.Snapshot()
	byKey := make(map[ResourceKey]ResourceRecord, len(records))
	for i := range records {
		record := records[i]
		combined.Resources[record.Key] = &record
		byKey[record.Key] = records[i]
	}
	if err := ValidateState(combined); err != nil {
		return err
	}
	order, err := combined.OwnedDeleteOrder(ResourceKey{})
	if err != nil {
		return err
	}
	for left, right := 0, len(order)-1; left < right; left, right = left+1, right-1 {
		order[left], order[right] = order[right], order[left]
	}

	root := records[0]
	gate := m.connectionGateFor(root, combined)
	if gate != nil {
		if root.Key.Kind == KindConnection {
			gate.beginExclusive()
			gate.operations.Lock()
			defer func() {
				gate.syncAdmission(m.store.Snapshot().Resources[root.Key])
				gate.operations.Unlock()
				gate.exclusive.Unlock()
			}()
		} else {
			if !gate.acquireRead() {
				return ErrParentDeleting
			}
			defer gate.operations.RUnlock()
		}
	}
	rootLock := m.resources.lock(root.Key)
	defer rootLock.Unlock()

	hasPartialObjects := false
	for _, key := range order {
		record, ok := byKey[key]
		if !ok {
			continue
		}
		observation, ensureErr := m.ensure(ctx, record, &root.Key)
		if !observation.ObjectRef.IsZero() {
			hasPartialObjects = true
		}
		if ensureErr != nil {
			return errors.Join(ensureErr, m.markGraphRoot(root, ensureErr, hasPartialObjects))
		}
	}
	return nil
}

// markGraphRoot retains graph intent when a dependency created a real object
// before the root itself was reached. A no-side-effect failure still leaves an
// absent root absent, matching single-resource Ensure crash semantics.
func (m *Manager) markGraphRoot(root ResourceRecord, cause error, hasPartialObjects bool) error {
	return m.store.Update(func(s *State) error {
		record := s.Resources[root.Key]
		if record == nil {
			if !hasPartialObjects {
				return nil
			}
			rootCopy := root
			record = &rootCopy
			s.Resources[root.Key] = record
		}
		record.Phase = PhaseCleanupPending
		record.Health = HealthUnknown
		record.Revision++
		record.LastError = cause.Error()
		return nil
	})
}

// Delete removes an owned graph while preserving every Owner/Requires
// dependency needed to retry a failed dependent. Independent cleanup continues.
func (m *Manager) Delete(ctx context.Context, key ResourceKey) error {
	snapshot := m.store.Snapshot()
	root := snapshot.Resources[key]
	var gate *connectionGate
	if key.Kind == KindConnection {
		gate = m.connectionGate(key)
		gate.beginExclusive()
	} else if root != nil {
		gate = m.connectionGateFor(*root, snapshot)
		// Cleanup is admitted even after creation closes. If a Connection writer
		// is waiting, RWMutex joins this operation before cleanup can continue.
		if gate != nil {
			gate.operations.RLock()
		}
	}
	if gate != nil && key.Kind != KindConnection {
		defer gate.operations.RUnlock()
	}

	joined := false
	if gate != nil && key.Kind == KindConnection {
		defer func() {
			if joined {
				gate.operations.Unlock()
			}
			gate.syncAdmission(m.store.Snapshot().Resources[key])
			gate.exclusive.Unlock()
		}()
		current := m.store.Snapshot().Resources[key]
		if current == nil || current.Phase == PhaseRemoved {
			return nil
		}
		// Close admission and publish Deleting before waiting on either the root
		// ResourceKey or admitted readers. New children fail immediately.
		if _, err := m.transition(key, PhaseDeleting, nil, nil); err != nil {
			return err
		}
	}
	if gate != nil && key.Kind == KindConnection {
		// Join admitted readers before taking the root key. A reader that was
		// admitted but has not acquired that key must be free to finish.
		gate.operations.Lock()
		joined = true
	}
	rootLock := m.resources.lock(key)
	defer rootLock.Unlock()

	// Re-read after exclusive admission so children admitted before Deleting are
	// included in this graph cleanup rather than left behind by a stale snapshot.
	snapshot = m.store.Snapshot()
	order, err := snapshot.OwnedDeleteOrder(key)
	if err != nil {
		return err
	}
	failed := map[ResourceKey]bool{}
	var errs []error
	for _, current := range order {
		record := snapshot.Resources[current]
		if record == nil || record.Phase == PhaseRemoved {
			continue
		}
		if current == key && len(failed) > 0 {
			markErr := m.mark(current, PhaseCleanupPending, ErrDependencyCleanupPending)
			failed[current] = true
			if markErr != nil {
				errs = append(errs, markErr)
			}
			continue
		}
		if blockedByFailedDependent(snapshot, failed, current) {
			failed[current] = true
			continue
		}
		if err := m.deleteOne(ctx, current, &key); err != nil {
			failed[current] = true
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func blockedByFailedDependent(snapshot State, failed map[ResourceKey]bool, dependency ResourceKey) bool {
	for failedKey := range failed {
		record := snapshot.Resources[failedKey]
		if record == nil {
			continue
		}
		if record.Owner != nil && *record.Owner == dependency {
			return true
		}
		for _, required := range record.Requires {
			if required == dependency {
				return true
			}
		}
	}
	return false
}

func (m *Manager) deleteOne(ctx context.Context, key ResourceKey, lockedRoot *ResourceKey) error {
	if lockedRoot == nil || *lockedRoot != key {
		lock := m.resources.lock(key)
		defer lock.Unlock()
	}
	record := m.store.Snapshot().Resources[key]
	if record == nil || record.Phase == PhaseRemoved {
		return nil
	}
	deletingRevision, err := m.transition(key, PhaseDeleting, nil, nil)
	if err != nil {
		return err
	}
	adapter, adapterErr := m.adapter(key.Kind)
	var deleteErr error
	if adapterErr != nil {
		deleteErr = adapterErr
	} else {
		deleteErr = adapter.Delete(ctx, record)
	}
	phase := PhaseRemoved
	if deleteErr != nil {
		phase = PhaseCleanupPending
	}
	_, updateErr := m.transition(key, phase, deleteErr, &deletingRevision)
	return errors.Join(deleteErr, updateErr)
}

// transition writes a phase and returns its committed Revision. A non-nil
// expected Revision makes this a compare-and-swap writeback for adapter results.
func (m *Manager) transition(key ResourceKey, phase Phase, cause error, expected *uint64) (uint64, error) {
	var revision uint64
	err := m.store.Update(func(s *State) error {
		record := s.Resources[key]
		if record == nil {
			if expected != nil {
				return fmt.Errorf("write %s at revision %d: %w", key.String(), *expected, ErrResourceConflict)
			}
			return nil
		}
		if expected != nil && record.Revision != *expected {
			return fmt.Errorf("write %s at revision %d, current revision %d: %w", key.String(), *expected, record.Revision, ErrResourceConflict)
		}
		record.Phase = phase
		record.Revision++
		revision = record.Revision
		if phase == PhaseCleanupPending {
			record.Health = HealthUnknown
		}
		if cause != nil {
			record.LastError = cause.Error()
		} else if phase != PhaseCleanupPending {
			record.LastError = ""
		}
		return nil
	})
	return revision, err
}

func (m *Manager) mark(key ResourceKey, phase Phase, cause error) error {
	_, err := m.transition(key, phase, cause, nil)
	return err
}

func (m *Manager) SetCurrentConnection(id string) error {
	return m.store.Update(func(s *State) error {
		if id != "" {
			key := ResourceKey{Kind: KindConnection, ID: id}
			record := s.Resources[key]
			if record == nil || record.Phase == PhaseRemoved {
				return fmt.Errorf("connection %s not found", id)
			}
		}
		s.CurrentConnectionID = id
		return nil
	})
}

// Recover retries pending cleanup and applies each active record's policy.
func (m *Manager) Recover(ctx context.Context) error {
	snapshot := m.store.Snapshot()
	var errs []error
	for _, key := range snapshot.SortedKeys() {
		// An earlier graph cleanup can remove later keys from this initial
		// snapshot. Re-read immediately before dispatch to avoid resurrection.
		record := m.store.Snapshot().Resources[key]
		if record == nil {
			continue
		}
		switch {
		case record.Phase == PhaseCleanupPending:
			errs = append(errs, m.Delete(ctx, key))
		case record.RecoveryPolicy == Recreate && record.Phase == PhaseActive:
			_, err := m.Ensure(ctx, *record)
			errs = append(errs, err)
		case record.RecoveryPolicy == ObserveOnly && record.Phase == PhaseActive:
			_, observeErr := m.Observe(ctx, key)
			if observeErr == nil {
				continue
			}
			expected := record.Revision
			updateErr := m.store.Update(func(state *State) error {
				current := state.Resources[key]
				if current == nil || current.Revision != expected {
					return fmt.Errorf("write observation failure for %s at revision %d: %w", key.String(), expected, ErrResourceConflict)
				}
				current.Health = HealthUnhealthy
				current.LastError = observeErr.Error()
				current.Revision++
				return nil
			})
			errs = append(errs, errors.Join(observeErr, updateErr))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) adapter(kind Kind) (Adapter, error) {
	adapter := m.adapters[kind]
	if adapter == nil {
		return nil, fmt.Errorf("adapter for %s not registered", kind)
	}
	return adapter, nil
}
