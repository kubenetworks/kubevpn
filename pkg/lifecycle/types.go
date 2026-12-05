package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

type Kind string
type Scope string
type Phase string
type Health string
type RecoveryPolicy string

const (
	KindConnection      Kind = "Connection"
	KindDataPlane       Kind = "DataPlaneRef"
	KindProxyAttachment Kind = "ProxyAttachment"
	KindSyncSession     Kind = "SyncSession"
	KindSyncRoute       Kind = "SyncRoute"
	KindSyncClone       Kind = "SyncClone"
	KindManagedSOCKS    Kind = "ManagedSOCKS"
	KindRoute           Kind = "Route"
	KindTrafficManager  Kind = "TrafficManager"
	KindTempKubeconfig  Kind = "TempKubeconfig"
	KindProcessSession  Kind = "ProcessSession"
)

const (
	ScopeDaemon   Scope = "Daemon"
	ScopeCluster  Scope = "Cluster"
	ScopeProcess  Scope = "Process"
	ScopeExternal Scope = "External"
)

const (
	PhaseCreating       Phase = "Creating"
	PhaseActive         Phase = "Active"
	PhaseDeleting       Phase = "Deleting"
	PhaseCleanupPending Phase = "CleanupPending"
	PhaseRemoved        Phase = "Removed"
)

const (
	HealthUnknown   Health = "Unknown"
	HealthHealthy   Health = "Healthy"
	HealthUnhealthy Health = "Unhealthy"
)

const (
	Recreate    RecoveryPolicy = "Recreate"
	ObserveOnly RecoveryPolicy = "ObserveOnly"
	Ephemeral   RecoveryPolicy = "Ephemeral"
)

type ResourceKey struct {
	Kind Kind
	ID   string
}

func (k ResourceKey) String() string {
	return string(k.Kind) + "/" + k.ID
}

type ObjectRef struct {
	Namespace string
	Name      string
	UID       string
	Path      string
}

func (o ObjectRef) IsZero() bool {
	return o == (ObjectRef{})
}

type DomainRef struct {
	Type    string
	Version int
	Payload json.RawMessage
}

type ResourceRecord struct {
	Key            ResourceKey
	Scope          Scope
	Owner          *ResourceKey
	Requires       []ResourceKey
	ObjectRef      ObjectRef
	Phase          Phase
	Health         Health
	RecoveryPolicy RecoveryPolicy
	Revision       uint64
	OperationID    string
	LastError      string
	DomainRef      DomainRef
}

type Observation struct {
	ObjectRef  ObjectRef
	Health     Health
	Revision   uint64
	Attributes map[string]string
}

type State struct {
	SchemaVersion       int
	CurrentConnectionID string
	Resources           map[ResourceKey]*ResourceRecord
	StoreRevision       uint64
}

func NewState() State {
	return State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{}}
}

func StableID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

func cloneKey(k ResourceKey) *ResourceKey {
	return &k
}

func (s State) Clone() State {
	out := NewState()
	out.SchemaVersion, out.CurrentConnectionID, out.StoreRevision = s.SchemaVersion, s.CurrentConnectionID, s.StoreRevision
	for key, r := range s.Resources {
		c := *r
		if r.Owner != nil {
			c.Owner = cloneKey(*r.Owner)
		}
		c.Requires = append([]ResourceKey(nil), r.Requires...)
		c.DomainRef.Payload = append(json.RawMessage(nil), r.DomainRef.Payload...)
		out.Resources[key] = &c
	}
	return out
}

func (s State) SortedKeys() []ResourceKey {
	keys := make([]ResourceKey, 0, len(s.Resources))
	for key := range s.Resources {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].String() < keys[j].String()
	})
	return keys
}

type Adapter interface {
	Ensure(context.Context, *ResourceRecord) (Observation, error)
	Delete(context.Context, *ResourceRecord) error
	Observe(context.Context, *ResourceRecord) (Observation, error)
}

type Store interface {
	Snapshot() State
	Update(func(*State) error) error
}
