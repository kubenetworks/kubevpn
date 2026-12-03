package lifecycle

import (
	"encoding/hex"
	"encoding/json"
	"reflect"
	"testing"
)

func TestOwnedDeleteOrderProtectsSharedDependency(t *testing.T) {
	manager := ResourceKey{Kind: KindTrafficManager, ID: "kubevpn/kubevpn-traffic-manager"}
	conn := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	data := ResourceKey{Kind: KindDataPlane, ID: "conn-a"}
	clone := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
	route := ResourceKey{Kind: KindSyncRoute, ID: "sync-a"}
	session := ResourceKey{Kind: KindSyncSession, ID: "sync-a"}
	s := NewState()
	s.Resources[manager] = &ResourceRecord{Key: manager, Phase: PhaseActive}
	s.Resources[conn] = &ResourceRecord{Key: conn, Requires: []ResourceKey{manager}, Phase: PhaseActive}
	s.Resources[data] = &ResourceRecord{Key: data, Owner: &conn, Phase: PhaseActive}
	s.Resources[session] = &ResourceRecord{Key: session, Owner: &conn, Phase: PhaseActive}
	s.Resources[clone] = &ResourceRecord{Key: clone, Owner: &session, Phase: PhaseActive}
	s.Resources[route] = &ResourceRecord{Key: route, Owner: &session, Requires: []ResourceKey{data, manager, clone}, Phase: PhaseActive}
	if err := ValidateState(s); err != nil {
		t.Fatal(err)
	}
	order, err := s.OwnedDeleteOrder(conn)
	if err != nil {
		t.Fatal(err)
	}
	index := map[ResourceKey]int{}
	for i, key := range order {
		index[key] = i
	}
	if index[route] > index[clone] || index[route] > index[data] || index[clone] > index[session] || index[session] > index[conn] {
		t.Fatalf("wrong delete order: %v", order)
	}
	if _, ok := index[manager]; ok {
		t.Fatal("shared manager entered owned delete order")
	}
}

func TestValidateStateRejectsCycle(t *testing.T) {
	a := ResourceKey{Kind: KindConnection, ID: "a"}
	b := ResourceKey{Kind: KindDataPlane, ID: "b"}
	s := NewState()
	s.Resources[a] = &ResourceRecord{Key: a, Requires: []ResourceKey{b}, Phase: PhaseActive}
	s.Resources[b] = &ResourceRecord{Key: b, Requires: []ResourceKey{a}, Phase: PhaseActive}
	if err := ValidateState(s); err == nil {
		t.Fatal("cycle accepted")
	}
}

func TestStateCloneIsDeepCopy(t *testing.T) {
	owner := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	dependency := ResourceKey{Kind: KindTrafficManager, ID: "manager"}
	key := ResourceKey{Kind: KindDataPlane, ID: "conn-a"}
	s := NewState()
	s.CurrentConnectionID = "conn-a"
	s.StoreRevision = 7
	s.Resources[key] = &ResourceRecord{
		Key:       key,
		Owner:     &owner,
		Requires:  []ResourceKey{dependency},
		DomainRef: DomainRef{Payload: json.RawMessage(`{"address":"192.168.0.2"}`)},
	}

	clone := s.Clone()
	clone.Resources[key].Owner.ID = "conn-b"
	clone.Resources[key].Requires[0].ID = "other-manager"
	clone.Resources[key].DomainRef.Payload[2] = 'X'

	if s.Resources[key].Owner.ID != "conn-a" {
		t.Fatal("clone shares owner with source")
	}
	if s.Resources[key].Requires[0].ID != "manager" {
		t.Fatal("clone shares requirements with source")
	}
	if string(s.Resources[key].DomainRef.Payload) != `{"address":"192.168.0.2"}` {
		t.Fatal("clone shares domain payload with source")
	}
	if clone.SchemaVersion != s.SchemaVersion || clone.CurrentConnectionID != s.CurrentConnectionID || clone.StoreRevision != s.StoreRevision {
		t.Fatal("clone did not preserve state metadata")
	}
}

func TestValidateStateRejectsInvalidRecords(t *testing.T) {
	key := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	missing := ResourceKey{Kind: KindDataPlane, ID: "missing"}
	tests := []struct {
		name  string
		state State
	}{
		{name: "unsupported schema", state: State{SchemaVersion: 1, Resources: map[ResourceKey]*ResourceRecord{}}},
		{name: "nil record", state: State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{key: nil}}},
		{name: "mismatched key", state: State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{key: {Key: ResourceKey{Kind: KindConnection, ID: "other"}}}}},
		{name: "empty ID", state: State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{{Kind: KindConnection}: {Key: ResourceKey{Kind: KindConnection}}}}},
		{name: "dangling owner", state: State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{key: {Key: key, Owner: &missing}}}},
		{name: "dangling requirement", state: State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{key: {Key: key, Requires: []ResourceKey{missing}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateState(tt.state); err == nil {
				t.Fatal("invalid state accepted")
			}
		})
	}
}

func TestSortedKeysAndStableIDAreDeterministic(t *testing.T) {
	s := NewState()
	keys := []ResourceKey{
		{Kind: KindTrafficManager, ID: "manager"},
		{Kind: KindConnection, ID: "conn-b"},
		{Kind: KindConnection, ID: "conn-a"},
	}
	for _, key := range keys {
		s.Resources[key] = &ResourceRecord{Key: key}
	}
	want := []ResourceKey{keys[2], keys[1], keys[0]}
	if got := s.SortedKeys(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected sorted keys: got %v, want %v", got, want)
	}

	id := StableID("ab", "c")
	if id != StableID("ab", "c") {
		t.Fatal("stable ID changed between calls")
	}
	if len(id) != 16 {
		t.Fatalf("unexpected stable ID length: %d", len(id))
	}
	if _, err := hex.DecodeString(id); err != nil {
		t.Fatalf("stable ID is not hexadecimal: %v", err)
	}
	if id == StableID("a", "bc") {
		t.Fatal("stable ID does not preserve part boundaries")
	}
}

func TestResourceKeyStringAndObjectRefIsZero(t *testing.T) {
	key := ResourceKey{Kind: KindConnection, ID: "conn-a"}
	if got, want := key.String(), "Connection/conn-a"; got != want {
		t.Fatalf("unexpected resource key: got %q, want %q", got, want)
	}
	if !(ObjectRef{}).IsZero() {
		t.Fatal("zero object ref is not zero")
	}
	if (ObjectRef{Name: "manager"}).IsZero() {
		t.Fatal("nonzero object ref is zero")
	}
}
