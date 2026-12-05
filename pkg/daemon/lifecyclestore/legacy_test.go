package lifecyclestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestMigrateLegacyPreservesConnectionAndSync(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{
		ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Namespace: "default",
		EnableSocks: true, SocksListen: "127.0.0.1:1080", SocksEgress: true,
	})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{
		{
			RequestRaw: raw, ConnectionID: "conn-a", OwnerID: "owner-a",
			ManagerNamespace: "kubevpn", WorkloadNamespace: "default",
			ExtraRouteInfo:       legacyRoute{ExtraCIDR: []string{"10.2.0.0/16"}, ExtraDomain: []string{"cluster.test"}, ExtraNodeIP: true},
			OriginKubeconfigPath: "/original/config", Image: "manager:v1", ImagePullSecretName: "pull-secret",
			SocksListenAddr: "127.0.0.1:1080", SocksEgress: true,
			Sync: &legacySync{
				WorkloadNamespace: "workloads", ManagerNamespace: "kubevpn",
				Headers: map[string]string{"version": "v1"}, Workloads: []string{"deployments/web", "deployments/api"},
				ExtraRouteInfo:  legacyRoute{ExtraCIDR: []string{"10.3.0.0/16"}, ExtraDomain: []string{"sync.test"}, ExtraNodeIP: true},
				TargetContainer: "app", TargetImage: "sync:v1",
				TargetWorkloadNames:  map[string]string{"deployments/web": "deployments/web-sync-a", "deployments/api": "deployments/api-sync-a"},
				OriginKubeconfigPath: "/sync/config", LocalDir: "/local", RemoteDir: "/remote",
			},
		},
		{RequestRaw: marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-b"}), ConnectionID: "conn-b", OwnerID: "owner-b", ManagerNamespace: "kubevpn", WorkloadNamespace: "other"},
	}}

	dir := t.TempDir()
	oldPath := filepath.Join(dir, "config.yaml")
	newPath := filepath.Join(dir, "resources.yaml")
	original := writeLegacyConfig(t, oldPath, legacy)
	if err := MigrateLegacy(oldPath, newPath); err != nil {
		t.Fatal(err)
	}

	state, err := Read(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentConnectionID != "conn-a" {
		t.Fatalf("current=%q", state.CurrentConnectionID)
	}
	counts := map[lifecycle.Kind]int{}
	for _, resource := range state.Resources {
		counts[resource.Key.Kind]++
	}
	wantCounts := map[lifecycle.Kind]int{
		lifecycle.KindTrafficManager: 1, lifecycle.KindConnection: 2, lifecycle.KindDataPlane: 2,
		lifecycle.KindSyncSession: 2, lifecycle.KindSyncClone: 2, lifecycle.KindSyncRoute: 2,
		lifecycle.KindManagedSOCKS: 1,
	}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Fatalf("counts=%v, want %v", counts, wantCounts)
	}

	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "kubevpn/kubevpn-traffic-manager"}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}
	connection := state.Resources[connectionKey]
	if connection == nil || connection.Owner != nil || !reflect.DeepEqual(connection.Requires, []lifecycle.ResourceKey{managerKey}) {
		t.Fatalf("connection relationships=%+v", connection)
	}
	if connection.Scope != lifecycle.ScopeDaemon || connection.Phase != lifecycle.PhaseActive || connection.Health != lifecycle.HealthUnknown || connection.RecoveryPolicy != lifecycle.Recreate {
		t.Fatalf("connection lifecycle=%+v", connection)
	}
	if manager := state.Resources[managerKey]; manager == nil || manager.Owner != nil || manager.ObjectRef.Namespace != "kubevpn" || manager.ObjectRef.Name != "kubevpn-traffic-manager" {
		t.Fatalf("manager=%+v", manager)
	}
	if dataPlane := state.Resources[dataPlaneKey]; dataPlane == nil || dataPlane.Owner == nil || *dataPlane.Owner != connectionKey {
		t.Fatalf("data plane=%+v", dataPlane)
	}

	var connectionPayload ConnectionPayload
	decodeDomainPayload(t, connection, "connection", &connectionPayload)
	if !bytes.Equal(connectionPayload.RequestRaw, raw) {
		t.Fatal("RequestRaw changed during migration")
	}
	var decodedRequest rpc.ConnectRequest
	if err := proto.Unmarshal(connectionPayload.RequestRaw, &decodedRequest); err != nil {
		t.Fatal(err)
	}
	if decodedRequest.ConnectionID != "conn-a" || decodedRequest.ManagerNamespace != "kubevpn" || decodedRequest.Namespace != "default" || !decodedRequest.EnableSocks {
		t.Fatalf("decoded request=%v", &decodedRequest)
	}
	if connectionPayload.OwnerID != "owner-a" || connectionPayload.ConnectionID != "conn-a" || connectionPayload.ManagerNamespace != "kubevpn" || connectionPayload.WorkloadNamespace != "default" ||
		connectionPayload.OriginKubeconfigPath != "/original/config" || connectionPayload.Image != "manager:v1" || connectionPayload.ImagePullSecretName != "pull-secret" {
		t.Fatalf("connection payload=%+v", connectionPayload)
	}
	if !reflect.DeepEqual(connectionPayload.ExtraRouteInfo.ExtraCIDR, []string{"10.2.0.0/16"}) || !reflect.DeepEqual(connectionPayload.ExtraRouteInfo.ExtraDomain, []string{"cluster.test"}) || !connectionPayload.ExtraRouteInfo.ExtraNodeIP {
		t.Fatalf("connection route=%+v", connectionPayload.ExtraRouteInfo)
	}

	socks := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: "conn-a"}]
	if socks == nil || socks.Owner == nil || *socks.Owner != connectionKey || socks.RecoveryPolicy != lifecycle.Recreate {
		t.Fatalf("socks=%+v", socks)
	}
	var socksPayload SocksPayload
	decodeDomainPayload(t, socks, "socks", &socksPayload)
	if socksPayload.SocksListenAddr != "127.0.0.1:1080" || !socksPayload.SocksEgress {
		t.Fatalf("socks payload=%+v", socksPayload)
	}

	for _, source := range []string{"deployments/web", "deployments/api"} {
		sessionID := lifecycle.StableID("conn-a", source)
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
		cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
		routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
		session := state.Resources[sessionKey]
		clone := state.Resources[cloneKey]
		route := state.Resources[routeKey]
		if session == nil || session.Owner == nil || *session.Owner != connectionKey || session.RecoveryPolicy != lifecycle.ObserveOnly {
			t.Fatalf("session %s=%+v", source, session)
		}
		if clone == nil || clone.Owner == nil || *clone.Owner != sessionKey || clone.RecoveryPolicy != lifecycle.ObserveOnly {
			t.Fatalf("clone %s=%+v", source, clone)
		}
		if route == nil || route.Owner == nil || *route.Owner != sessionKey || !reflect.DeepEqual(route.Requires, []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey}) || route.RecoveryPolicy != lifecycle.ObserveOnly {
			t.Fatalf("route %s=%+v", source, route)
		}
		var syncPayload SyncPayload
		decodeDomainPayload(t, session, "sync", &syncPayload)
		if syncPayload.SessionID != sessionID || syncPayload.Source != source || syncPayload.SourceUID != "" {
			t.Fatalf("sync identity=%+v", syncPayload)
		}
		if syncPayload.WorkloadNamespace != "workloads" || syncPayload.ManagerNamespace != "kubevpn" || !reflect.DeepEqual(syncPayload.Headers, map[string]string{"version": "v1"}) ||
			!reflect.DeepEqual(syncPayload.Workloads, []string{"deployments/web", "deployments/api"}) || syncPayload.TargetContainer != "app" || syncPayload.TargetImage != "sync:v1" ||
			!reflect.DeepEqual(syncPayload.TargetWorkloadNames, map[string]string{"deployments/web": "deployments/web-sync-a", "deployments/api": "deployments/api-sync-a"}) ||
			syncPayload.OriginKubeconfigPath != "/sync/config" || syncPayload.LocalDir != "/local" || syncPayload.RemoteDir != "/remote" {
			t.Fatalf("sync payload=%+v", syncPayload)
		}
		if !reflect.DeepEqual(syncPayload.ExtraRouteInfo.ExtraCIDR, []string{"10.3.0.0/16"}) || !reflect.DeepEqual(syncPayload.ExtraRouteInfo.ExtraDomain, []string{"sync.test"}) || !syncPayload.ExtraRouteInfo.ExtraNodeIP {
			t.Fatalf("sync route payload=%+v", syncPayload.ExtraRouteInfo)
		}
		wantClone := syncPayload.TargetWorkloadNames[source]
		wantObjectName := map[string]string{"deployments/web": "web-sync-a", "deployments/api": "api-sync-a"}[source]
		if syncPayload.CloneRef.Namespace != "workloads" || syncPayload.CloneRef.Name != wantClone {
			t.Fatalf("canonical clone ref=%+v", syncPayload.CloneRef)
		}
		if clone.ObjectRef.Namespace != "workloads" || clone.ObjectRef.Name != wantObjectName {
			t.Fatalf("clone object ref must be directly usable by adapters: %+v", clone.ObjectRef)
		}
		if session.ObjectRef.Namespace != "workloads" || session.ObjectRef.Name != source {
			t.Fatalf("source ref=%+v", session.ObjectRef)
		}
	}

	assertPrivateFile(t, newPath)
	assertPrivateFile(t, oldPath+".v1.backup")
	backup, err := os.ReadFile(oldPath + ".v1.backup")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(backup, original) {
		t.Fatal("backup differs from legacy source")
	}
	unchanged, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unchanged, original) {
		t.Fatal("migration changed legacy source")
	}
}

func TestMigrateLegacyConsumesSyncSessionsDeterministically(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Namespace: "default"})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{
		RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", WorkloadNamespace: "default",
		Sync: &legacySync{
			WorkloadNamespace: "workloads", ManagerNamespace: "kubevpn", Workloads: []string{"deployments/legacy"},
			TargetWorkloadNames: map[string]string{"deployments/legacy": "deployments/legacy-sync"}, LocalDir: "/legacy/local", RemoteDir: "/legacy/remote",
		},
		SyncSessions: []*legacySync{
			{
				SessionID: "session-b", WorkloadNamespace: "workloads", ManagerNamespace: "kubevpn", Headers: map[string]string{"user": "bob"},
				Workloads: []string{"deployments/a"}, TargetContainer: "app-b", TargetImage: "sync:b",
				TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync"}, OriginKubeconfigPath: "/b/config", LocalDir: "/b/local", RemoteDir: "/b/remote",
			},
			{
				SessionID: "session-a", WorkloadNamespace: "workloads", ManagerNamespace: "kubevpn", Headers: map[string]string{"user": "alice"},
				Workloads: []string{"deployments/z"}, ExtraRouteInfo: legacyRoute{ExtraCIDR: []string{"10.3.0.0/16"}, ExtraDomain: []string{"sync.test"}, ExtraNodeIP: true},
				TargetContainer: "app-a", TargetImage: "sync:a", TargetWorkloadNames: map[string]string{"deployments/z": "deployments/z-sync"},
				OriginKubeconfigPath: "/a/config", LocalDir: "/a/local", RemoteDir: "/a/remote",
			},
		},
	}}}

	dir := t.TempDir()
	oldPath := filepath.Join(dir, "config.yaml")
	newPath := filepath.Join(dir, "resources.yaml")
	writeLegacyConfig(t, oldPath, legacy)
	if err := MigrateLegacy(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	state, err := Read(newPath)
	if err != nil {
		t.Fatal(err)
	}

	legacyID := lifecycle.StableID("conn-a", "deployments/legacy")
	if state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: legacyID}] == nil {
		t.Fatal("legacy single sync was dropped")
	}
	for _, want := range []struct {
		sessionID string
		source    string
		clone     string
		user      string
		localDir  string
	}{
		{sessionID: "session-a", source: "deployments/z", clone: "deployments/z-sync", user: "alice", localDir: "/a/local"},
		{sessionID: "session-b", source: "deployments/a", clone: "deployments/a-sync", user: "bob", localDir: "/b/local"},
	} {
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: want.sessionID}
		session := state.Resources[sessionKey]
		if session == nil || session.Owner == nil || session.Owner.ID != "conn-a" || session.ObjectRef.Name != want.source {
			t.Fatalf("session %s=%+v", want.sessionID, session)
		}
		var payload SyncPayload
		decodeDomainPayload(t, session, "sync", &payload)
		if payload.SessionID != want.sessionID || payload.Source != want.source || payload.LocalDir != want.localDir || payload.Headers["user"] != want.user ||
			!reflect.DeepEqual(payload.Workloads, []string{want.source}) || payload.TargetWorkloadNames[want.source] != want.clone || payload.CloneRef.Name != want.clone {
			t.Fatalf("session payload %s=%+v", want.sessionID, payload)
		}
		clone := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: want.sessionID}]
		route := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: want.sessionID}]
		if clone == nil || route == nil || clone.Owner == nil || *clone.Owner != sessionKey || route.Owner == nil || *route.Owner != sessionKey {
			t.Fatalf("incomplete resources for %s: clone=%+v route=%+v", want.sessionID, clone, route)
		}
	}
	counts := map[lifecycle.Kind]int{}
	for _, resource := range state.Resources {
		counts[resource.Key.Kind]++
	}
	if counts[lifecycle.KindSyncSession] != 3 || counts[lifecycle.KindSyncClone] != 3 || counts[lifecycle.KindSyncRoute] != 3 {
		t.Fatalf("migration dropped old or new sessions: %v", counts)
	}
	firstOutput, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}

	legacy.SecondaryConnect[0].SyncSessions[0], legacy.SecondaryConnect[0].SyncSessions[1] = legacy.SecondaryConnect[0].SyncSessions[1], legacy.SecondaryConnect[0].SyncSessions[0]
	reversedOldPath := filepath.Join(dir, "reversed-config.yaml")
	reversedNewPath := filepath.Join(dir, "reversed-resources.yaml")
	writeLegacyConfig(t, reversedOldPath, legacy)
	if err = MigrateLegacy(reversedOldPath, reversedNewPath); err != nil {
		t.Fatal(err)
	}
	secondOutput, err := os.ReadFile(reversedNewPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstOutput, secondOutput) {
		t.Fatal("migration output depends on SyncSessions input order")
	}
}

func TestMigrateLegacySplitsMultiSourceIdentifiedSession(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Namespace: "default"})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{
		RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", WorkloadNamespace: "default",
		SyncSessions: []*legacySync{{
			SessionID: "group-id", WorkloadNamespace: "workloads", ManagerNamespace: "kubevpn", Headers: map[string]string{"user": "alice"},
			Workloads: []string{"deployments/z", "deployments/a"}, TargetContainer: "app", TargetImage: "sync:v1",
			TargetWorkloadNames:  map[string]string{"deployments/z": "deployments/z-sync", "deployments/a": "deployments/a-sync"},
			OriginKubeconfigPath: "/sync/config", LocalDir: "/local", RemoteDir: "/remote",
		}},
	}}}
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "config.yaml")
	newPath := filepath.Join(dir, "resources.yaml")
	writeLegacyConfig(t, oldPath, legacy)
	if err := MigrateLegacy(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	state, err := Read(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: "group-id"}] != nil {
		t.Fatal("multi-source group retained a single ambiguous lifecycle ID")
	}
	for _, source := range []string{"deployments/z", "deployments/a"} {
		id := lifecycle.StableID("group-id", source)
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: id}
		cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: id}
		routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: id}
		session := state.Resources[sessionKey]
		clone := state.Resources[cloneKey]
		route := state.Resources[routeKey]
		if session == nil || clone == nil || route == nil {
			t.Fatalf("source %s did not receive matching session/clone/route IDs %s", source, id)
		}
		if clone.Owner == nil || *clone.Owner != sessionKey || route.Owner == nil || *route.Owner != sessionKey {
			t.Fatalf("split ownership for %s: clone=%+v route=%+v", source, clone, route)
		}
		var payload SyncPayload
		decodeDomainPayload(t, session, "sync", &payload)
		if payload.SessionID != id || payload.Source != source || payload.TargetWorkloadNames[source] != "deployments/"+strings.TrimPrefix(source, "deployments/")+"-sync" {
			t.Fatalf("split payload for %s=%+v", source, payload)
		}
		if !reflect.DeepEqual(payload.Workloads, []string{"deployments/z", "deployments/a"}) || payload.LocalDir != "/local" || payload.RemoteDir != "/remote" {
			t.Fatalf("split lost original group configuration for %s: %+v", source, payload)
		}
	}
}

func TestMigrateLegacyCreatesSocksFromRawRequest(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a", EnableSocks: true, SocksListen: "127.0.0.1:0", SocksEgress: true})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn"}}}
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "config.yaml")
	newPath := filepath.Join(dir, "resources.yaml")
	writeLegacyConfig(t, oldPath, legacy)
	if err := MigrateLegacy(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	state, err := Read(newPath)
	if err != nil {
		t.Fatal(err)
	}
	socks := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: "conn-a"}]
	if socks == nil {
		t.Fatal("SOCKS resource was not recovered from RequestRaw")
	}
	var payload SocksPayload
	decodeDomainPayload(t, socks, "socks", &payload)
	if payload.SocksListenAddr != "127.0.0.1:0" || !payload.SocksEgress {
		t.Fatalf("socks payload=%+v", payload)
	}
}

func TestMigrateLegacyRejectsInvalidInputWithoutSideEffects(t *testing.T) {
	validRaw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a"})
	validRecord := func() *legacyRecord {
		return &legacyRecord{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn"}
	}
	tests := []struct {
		name   string
		data   []byte
		config *legacyConfig
	}{
		{name: "empty document", data: []byte("  \n")},
		{name: "null document", data: []byte("null\n")},
		{name: "malformed document", data: []byte("SecondaryConnect: [\n")},
		{name: "null record", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{nil}}},
		{name: "empty RequestRaw", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{ConnectionID: "conn-a"}}}},
		{name: "missing ConnectionID", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw}}}},
		{name: "future schema", config: &legacyConfig{SchemaVersion: 2, SecondaryConnect: []*legacyRecord{validRecord()}}},
		{name: "negative schema", config: &legacyConfig{SchemaVersion: -1, SecondaryConnect: []*legacyRecord{validRecord()}}},
		{name: "invalid RequestRaw", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: []byte{0xff}, ConnectionID: "conn-a"}}}},
		{name: "duplicate ConnectionID", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{validRecord(), validRecord()}}},
		{name: "duplicate identified session", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", SyncSessions: []*legacySync{
			{SessionID: "shared", WorkloadNamespace: "default", Workloads: []string{"deployments/a"}, TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync"}},
			{SessionID: "shared", WorkloadNamespace: "default", Workloads: []string{"deployments/b"}, TargetWorkloadNames: map[string]string{"deployments/b": "deployments/b-sync"}},
		}}}}},
		{name: "duplicate source across legacy and identified sessions", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn",
			Sync:         &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync"}},
			SyncSessions: []*legacySync{{SessionID: "session-new", WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-new"}}},
		}}}},
		{name: "duplicate source across identified sessions", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", SyncSessions: []*legacySync{
			{SessionID: "session-a", WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-a"}},
			{SessionID: "session-b", WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-b"}},
		}}}}},
		{name: "duplicate identified session across connections", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{
			{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", SyncSessions: []*legacySync{{SessionID: "shared", WorkloadNamespace: "default", Workloads: []string{"deployments/a"}, TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync"}}}},
			{RequestRaw: validRaw, ConnectionID: "conn-b", ManagerNamespace: "kubevpn", SyncSessions: []*legacySync{{SessionID: "shared", WorkloadNamespace: "default", Workloads: []string{"deployments/b"}, TargetWorkloadNames: map[string]string{"deployments/b": "deployments/b-sync"}}}},
		}}},
		{name: "duplicate sync source", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web", "deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-a"}}}}}},
		{name: "missing clone target", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{}}}}}},
		{name: "empty clone target", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": ""}}}}}},
		{name: "empty effective sync namespace", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-a"}}}}}},
		{name: "malformed clone target", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "web-sync-a"}}}}}},
		{name: "clone target with extra separator", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web/sync"}}}}}},
		{name: "duplicate clone target across sources", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web", "deployments/api"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/shared-sync", "deployments/api": "deployments/shared-sync"}}}}}},
		{name: "duplicate clone target across connections", config: &legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{
			{RequestRaw: validRaw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/shared-sync"}}},
			{RequestRaw: validRaw, ConnectionID: "conn-b", ManagerNamespace: "kubevpn", Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/api"}, TargetWorkloadNames: map[string]string{"deployments/api": "deployments/shared-sync"}}},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			oldPath := filepath.Join(dir, "config.yaml")
			newPath := filepath.Join(dir, "resources.yaml")
			var original []byte
			if tt.config != nil {
				original = writeLegacyConfig(t, oldPath, *tt.config)
			} else {
				original = tt.data
				if err := os.WriteFile(oldPath, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := MigrateLegacy(oldPath, newPath); err == nil {
				t.Fatal("migration accepted invalid legacy input")
			}
			assertFileContent(t, oldPath, original)
			assertNotExist(t, newPath)
			assertNotExist(t, oldPath+".v1.backup")
		})
	}
}

func TestMigrateLegacyBackupHandling(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a"})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn"}}}

	t.Run("identical backup is reused", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "config.yaml")
		newPath := filepath.Join(dir, "resources.yaml")
		original := writeLegacyConfig(t, oldPath, legacy)
		if err := os.WriteFile(oldPath+".v1.backup", original, 0600); err != nil {
			t.Fatal(err)
		}
		if err := MigrateLegacy(oldPath, newPath); err != nil {
			t.Fatal(err)
		}
		assertFileContent(t, oldPath+".v1.backup", original)
		assertPrivateFile(t, oldPath+".v1.backup")
	})

	t.Run("conflicting backup is preserved", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "config.yaml")
		newPath := filepath.Join(dir, "resources.yaml")
		original := writeLegacyConfig(t, oldPath, legacy)
		conflicting := []byte("do not overwrite\n")
		if err := os.WriteFile(oldPath+".v1.backup", conflicting, 0600); err != nil {
			t.Fatal(err)
		}
		if err := MigrateLegacy(oldPath, newPath); err == nil {
			t.Fatal("migration overwrote a conflicting backup")
		}
		assertFileContent(t, oldPath, original)
		assertFileContent(t, oldPath+".v1.backup", conflicting)
		assertNotExist(t, newPath)
	})
}

func TestReadEitherUsesLegacyWithoutWriting(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a"})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{
		RequestRaw: raw, ConnectionID: "conn-a", OwnerID: "owner-a", ManagerNamespace: "kubevpn",
		Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-a"}},
	}}}
	dir := t.TempDir()
	primary := filepath.Join(dir, "resources.yaml")
	legacyPath := filepath.Join(dir, "config.yaml")
	original := writeLegacyConfig(t, legacyPath, legacy)

	state, err := ReadEither(primary, legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentConnectionID != "conn-a" || state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: lifecycle.StableID("conn-a", "deployments/web")}] == nil {
		t.Fatalf("state=%+v", state)
	}
	assertFileContent(t, legacyPath, original)
	assertNotExist(t, primary)
	assertNotExist(t, legacyPath+".v1.backup")
}

func TestReadEitherSyncDomainPayloadsDoNotAlias(t *testing.T) {
	raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a"})
	legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{
		RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn",
		Sync: &legacySync{WorkloadNamespace: "default", Workloads: []string{"deployments/web"}, TargetWorkloadNames: map[string]string{"deployments/web": "deployments/web-sync-a"}},
	}}}
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "config.yaml")
	original := writeLegacyConfig(t, legacyPath, legacy)
	state, err := ReadEither(filepath.Join(dir, "resources.yaml"), legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := lifecycle.StableID("conn-a", "deployments/web")
	session := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}]
	clone := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}]
	route := state.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}]
	clonePayload := bytes.Clone(clone.DomainRef.Payload)
	routePayload := bytes.Clone(route.DomainRef.Payload)
	session.DomainRef.Payload[0] = '['
	if !bytes.Equal(clone.DomainRef.Payload, clonePayload) || !bytes.Equal(route.DomainRef.Payload, routePayload) {
		t.Fatal("mutating SyncSession payload changed clone or route payload")
	}
	clone.DomainRef.Payload[1] = 'X'
	if !bytes.Equal(route.DomainRef.Payload, routePayload) {
		t.Fatal("mutating SyncClone payload changed route payload")
	}
	assertFileContent(t, legacyPath, original)
}

func TestReadEitherPrefersPrimary(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "resources.yaml")
	legacyPath := filepath.Join(dir, "config.yaml")
	store, err := Open(primary)
	if err != nil {
		t.Fatal(err)
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "primary"}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
		state.CurrentConnectionID = "primary"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("not valid legacy YAML: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := ReadEither(primary, legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentConnectionID != "primary" || state.Resources[key] == nil {
		t.Fatalf("state=%+v", state)
	}
	assertNotExist(t, legacyPath+".v1.backup")
}

func TestOpenWithMigration(t *testing.T) {
	t.Run("migrates legacy only when primary is absent", func(t *testing.T) {
		raw := marshalConnectRequest(t, &rpc.ConnectRequest{ConnectionID: "conn-a"})
		legacy := legacyConfig{SchemaVersion: 1, SecondaryConnect: []*legacyRecord{{RequestRaw: raw, ConnectionID: "conn-a", ManagerNamespace: "kubevpn"}}}
		dir := t.TempDir()
		primary := filepath.Join(dir, "resources.yaml")
		legacyPath := filepath.Join(dir, "config.yaml")
		writeLegacyConfig(t, legacyPath, legacy)
		store, err := OpenWithMigration(primary, legacyPath)
		if err != nil {
			t.Fatal(err)
		}
		if store.Snapshot().CurrentConnectionID != "conn-a" {
			t.Fatalf("snapshot=%+v", store.Snapshot())
		}
		assertPrivateFile(t, primary)
		assertPrivateFile(t, legacyPath+".v1.backup")
	})

	t.Run("existing primary does not inspect legacy", func(t *testing.T) {
		dir := t.TempDir()
		primary := filepath.Join(dir, "resources.yaml")
		legacyPath := filepath.Join(dir, "config.yaml")
		store, err := Open(primary)
		if err != nil {
			t.Fatal(err)
		}
		key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "primary"}
		if err := store.Update(func(state *lifecycle.State) error {
			state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
			state.CurrentConnectionID = "primary"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyPath, []byte("invalid: [\n"), 0600); err != nil {
			t.Fatal(err)
		}
		opened, err := OpenWithMigration(primary, legacyPath)
		if err != nil {
			t.Fatal(err)
		}
		if opened.Snapshot().CurrentConnectionID != "primary" {
			t.Fatalf("snapshot=%+v", opened.Snapshot())
		}
		assertNotExist(t, legacyPath+".v1.backup")
	})

	t.Run("missing files open empty store without writing", func(t *testing.T) {
		dir := t.TempDir()
		primary := filepath.Join(dir, "resources.yaml")
		legacyPath := filepath.Join(dir, "config.yaml")
		store, err := OpenWithMigration(primary, legacyPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(store.Snapshot().Resources) != 0 {
			t.Fatalf("snapshot=%+v", store.Snapshot())
		}
		assertNotExist(t, primary)
		assertNotExist(t, legacyPath+".v1.backup")
	})
}

func marshalConnectRequest(t *testing.T, request *rpc.ConnectRequest) []byte {
	t.Helper()
	raw, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeLegacyConfig(t *testing.T, path string, config legacyConfig) []byte {
	t.Helper()
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return data
}

func decodeDomainPayload(t *testing.T, resource *lifecycle.ResourceRecord, wantType string, target any) {
	t.Helper()
	if resource.DomainRef.Type != wantType || resource.DomainRef.Version != 1 {
		t.Fatalf("domain ref=%+v", resource.DomainRef)
	}
	if err := json.Unmarshal(resource.DomainRef.Payload, target); err != nil {
		t.Fatal(err)
	}
}

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("%s mode=%o", path, info.Mode().Perm())
	}
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s content changed", path)
	}
}

func assertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists or returned unexpected error: %v", path, err)
	}
}
