package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
)

// Manager coordinates lifecycle state transitions and adapter side effects.
// Its operation lock is intentionally global until per-connection admission is
// introduced; graphMu additionally prevents graph creations from interleaving.
type Manager struct {
	mu       sync.Mutex
	graphMu  sync.Mutex
	store    Store
	adapters map[Kind]Adapter
}

func NewManager(store Store, adapters map[Kind]Adapter) *Manager {
	return &Manager{store: store, adapters: adapters}
}

func (m *Manager) Snapshot() State {
	return m.store.Snapshot()
}

// Observe reads real state without persisting the returned observation.
func (m *Manager) Observe(ctx context.Context, key ResourceKey) (Observation, error) {
	record := m.store.Snapshot().Resources[key]
	if record == nil {
		return Observation{}, fmt.Errorf("resource %s not found", key.String())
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
	m.mu.Lock()
	defer m.mu.Unlock()

	if record.Owner != nil {
		parent := m.store.Snapshot().Resources[*record.Owner]
		if parent != nil && (parent.Phase == PhaseDeleting || parent.Phase == PhaseCleanupPending || parent.Phase == PhaseRemoved) {
			return Observation{}, ErrParentDeleting
		}
	}
	adapter, err := m.adapter(record.Key.Kind)
	if err != nil {
		return Observation{}, err
	}
	if record.OperationID == "" {
		record.OperationID = uuid.NewString()
	}
	record.Phase = PhaseCreating
	record.Health = HealthUnknown
	record.Revision++
	if err := m.store.Update(func(s *State) error {
		s.Resources[record.Key] = &record
		return nil
	}); err != nil {
		return Observation{}, err
	}

	observation, ensureErr := adapter.Ensure(ctx, &record)
	updateErr := m.store.Update(func(s *State) error {
		current := s.Resources[record.Key]
		if observation.ObjectRef.IsZero() && ensureErr != nil {
			delete(s.Resources, record.Key)
			return nil
		}
		if current == nil {
			current = &record
			s.Resources[record.Key] = current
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

// EnsureGraph creates every supplied resource in Owner/Requires dependency
// order, including shared requirements outside the root's ownership subtree.
// Adapters must deduplicate retries by stable ResourceKey and OperationID,
// adopting or returning the existing object instead of creating a duplicate.
func (m *Manager) EnsureGraph(ctx context.Context, records []ResourceRecord) error {
	if len(records) == 0 {
		return nil
	}
	m.graphMu.Lock()
	defer m.graphMu.Unlock()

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
	hasPartialObjects := false
	for _, key := range order {
		record, ok := byKey[key]
		if !ok {
			continue
		}
		observation, ensureErr := m.Ensure(ctx, record)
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
	m.mu.Lock()
	defer m.mu.Unlock()

	snapshot := m.store.Snapshot()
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
		if err := m.deleteOne(ctx, current); err != nil {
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

func (m *Manager) deleteOne(ctx context.Context, key ResourceKey) error {
	record := m.store.Snapshot().Resources[key]
	if record == nil || record.Phase == PhaseRemoved {
		return nil
	}
	if err := m.mark(key, PhaseDeleting, nil); err != nil {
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
	return errors.Join(deleteErr, m.mark(key, phase, deleteErr))
}

func (m *Manager) mark(key ResourceKey, phase Phase, cause error) error {
	return m.store.Update(func(s *State) error {
		record := s.Resources[key]
		if record == nil {
			return nil
		}
		record.Phase = phase
		record.Revision++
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
}

func (m *Manager) SetCurrentConnection(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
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
			_, err := m.Observe(ctx, key)
			errs = append(errs, err)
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
