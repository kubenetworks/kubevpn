// Package resourceadapter connects lifecycle resources to their domain implementations.
package resourceadapter

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// SyncHooks contains the domain operations used by the three independent sync
// adapters. ResolveSource is consumed by daemon admission; the other hooks are
// invoked only for the resource kind that owns the operation.
type SyncHooks struct {
	ResolveSource func(context.Context, string) (canonical, uid string, err error)
	EnsureClone   func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)
	EnsureRoute   func(context.Context, *lifecycle.ResourceRecord) error
	DeleteRoute   func(context.Context, *lifecycle.ResourceRecord) error
	DeleteClone   func(context.Context, *lifecycle.ResourceRecord) error
	StopWorkers   func(context.Context, *lifecycle.ResourceRecord) error
	Observe       func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)
}

// SyncAdapter validates and stops the daemon-owned sync session. Clone and route
// side effects deliberately belong to their own adapters.
type SyncAdapter struct{ Hooks SyncHooks }

func (a SyncAdapter) Ensure(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	var payload lifecyclestore.SyncPayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		return lifecycle.Observation{}, err
	}
	if payload.SourceUID == "" {
		return lifecycle.Observation{}, errors.New("sync source UID is required")
	}
	return lifecycle.Observation{Health: lifecycle.HealthUnknown}, nil
}

func (a SyncAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Hooks.StopWorkers == nil {
		return errors.New("sync worker stop hook is required")
	}
	return a.Hooks.StopWorkers(ctx, record)
}

func (a SyncAdapter) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return observeSync(ctx, record, a.Hooks.Observe)
}

// SyncCloneAdapter owns only the cloned workload and its observation.
type SyncCloneAdapter struct{ Hooks SyncHooks }

func (a SyncCloneAdapter) Ensure(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.Hooks.EnsureClone == nil {
		return lifecycle.Observation{}, errors.New("sync clone ensure hook is required")
	}
	if !record.ObjectRef.IsZero() {
		observation, err := observeSync(ctx, record, a.Hooks.Observe)
		if observation.ObjectRef.IsZero() {
			observation.ObjectRef = record.ObjectRef
		}
		if err != nil {
			return observation, err
		}
		if observation.Health == lifecycle.HealthHealthy {
			return observation, nil
		}
	}
	return a.Hooks.EnsureClone(ctx, record)
}

func (a SyncCloneAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Hooks.DeleteClone == nil {
		return errors.New("sync clone delete hook is required")
	}
	return a.Hooks.DeleteClone(ctx, record)
}

func (a SyncCloneAdapter) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return observeSync(ctx, record, a.Hooks.Observe)
}

// SyncRouteAdapter owns only manager route publication and removal.
type SyncRouteAdapter struct{ Hooks SyncHooks }

func (a SyncRouteAdapter) Ensure(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.Hooks.EnsureRoute == nil {
		return lifecycle.Observation{}, errors.New("sync route ensure hook is required")
	}
	var payload lifecyclestore.SyncPayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		return lifecycle.Observation{}, err
	}
	ref := record.ObjectRef
	if ref.IsZero() {
		ref = lifecycle.ObjectRef{Namespace: payload.WorkloadNamespace, Name: payload.Source, Path: payload.Source}
	}
	// A route may have been published before a process crash. Always retain its
	// stable reference so Manager records CleanupPending instead of dropping the
	// only deletion handle when EnsureRoute returns an error.
	return lifecycle.Observation{ObjectRef: ref, Health: lifecycle.HealthHealthy}, a.Hooks.EnsureRoute(ctx, record)
}

func (a SyncRouteAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Hooks.DeleteRoute == nil {
		return errors.New("sync route delete hook is required")
	}
	return a.Hooks.DeleteRoute(ctx, record)
}

func (a SyncRouteAdapter) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return observeSync(ctx, record, a.Hooks.Observe)
}

func observeSync(ctx context.Context, record *lifecycle.ResourceRecord, observe func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)) (lifecycle.Observation, error) {
	if observe == nil {
		return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
	}
	return observe(ctx, record)
}
