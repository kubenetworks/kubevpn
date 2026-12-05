package lifecyclestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

const legacyConfigSchemaVersion = 1

// legacyConfig and its records mirror the historical daemon/action disk DTOs.
// They deliberately remain local so this package does not import daemon actions.
type legacyConfig struct {
	SchemaVersion    int             `json:"SchemaVersion,omitempty"`
	SecondaryConnect []*legacyRecord `json:"SecondaryConnect"`
}

type legacyRecord struct {
	RequestRaw           []byte        `json:"RequestRaw,omitempty"`
	ManagerNamespace     string        `json:"ManagerNamespace"`
	WorkloadNamespace    string        `json:"WorkloadNamespace"`
	ExtraRouteInfo       legacyRoute   `json:"ExtraRouteInfo"`
	OriginKubeconfigPath string        `json:"OriginKubeconfigPath"`
	Image                string        `json:"Image"`
	ImagePullSecretName  string        `json:"ImagePullSecretName"`
	OwnerID              string        `json:"OwnerID,omitempty"`
	ConnectionID         string        `json:"ConnectionID"`
	Sync                 *legacySync   `json:"Sync"`
	SyncSessions         []*legacySync `json:"SyncSessions,omitempty"`
	SocksListenAddr      string        `json:"SocksListenAddr,omitempty"`
	SocksEgress          bool          `json:"SocksEgress,omitempty"`
}

type legacyRoute struct {
	ExtraCIDR   []string `json:"ExtraCIDR"`
	ExtraDomain []string `json:"ExtraDomain"`
	ExtraNodeIP bool     `json:"ExtraNodeIP"`
}

type legacySync struct {
	SessionID            string            `json:"SessionID,omitempty"`
	WorkloadNamespace    string            `json:"WorkloadNamespace"`
	ManagerNamespace     string            `json:"ManagerNamespace"`
	Headers              map[string]string `json:"Headers"`
	Workloads            []string          `json:"Workloads"`
	ExtraRouteInfo       legacyRoute       `json:"ExtraRouteInfo"`
	TargetContainer      string            `json:"TargetContainer"`
	TargetImage          string            `json:"TargetImage"`
	TargetWorkloadNames  map[string]string `json:"TargetWorkloadNames"`
	OriginKubeconfigPath string            `json:"OriginKubeconfigPath"`
	LocalDir             string            `json:"LocalDir"`
	RemoteDir            string            `json:"RemoteDir"`
}

// MigrateLegacy converts a complete v1 snapshot, preserves a private backup,
// and only then atomically publishes the v2 lifecycle graph.
func MigrateLegacy(legacyPath, newPath string) error {
	state, err := readLegacy(legacyPath)
	if err != nil {
		return err
	}
	if err := copyPrivateFile(legacyPath, legacyPath+".v1.backup"); err != nil {
		return err
	}
	return writeStateFile(newPath, state)
}

// OpenWithMigration opens v2 directly when present, migrates an existing v1
// snapshot only when v2 is absent, and opens an empty store when neither exists.
func OpenWithMigration(newPath, legacyPath string) (*FileStore, error) {
	if _, err := os.Stat(newPath); err == nil {
		return Open(newPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Stat(legacyPath); err == nil {
		if err := MigrateLegacy(legacyPath, newPath); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return Open(newPath)
}

// ReadEither reads v2 when present. Falling back to v1 converts only in memory
// and never creates a backup or a v2 file.
func ReadEither(primary, legacy string) (lifecycle.State, error) {
	state, err := Read(primary)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	return readLegacy(legacy)
}

type legacyCloneIdentity struct {
	namespace string
	target    string
}

func readLegacy(path string) (lifecycle.State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return lifecycle.State{}, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return lifecycle.State{}, errors.New("legacy configuration is empty")
	}
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return lifecycle.State{}, err
	}
	if len(bytes.TrimSpace(jsonData)) == 0 || bytes.Equal(bytes.TrimSpace(jsonData), []byte("null")) {
		return lifecycle.State{}, errors.New("legacy configuration is empty")
	}
	var legacy legacyConfig
	if err := json.Unmarshal(jsonData, &legacy); err != nil {
		return lifecycle.State{}, err
	}
	if legacy.SchemaVersion < 0 || legacy.SchemaVersion > legacyConfigSchemaVersion {
		return lifecycle.State{}, fmt.Errorf("unsupported legacy schema %d", legacy.SchemaVersion)
	}

	state := lifecycle.NewState()
	connectionIDs := make(map[string]struct{}, len(legacy.SecondaryConnect))
	cloneOwners := make(map[legacyCloneIdentity]string)
	for i, record := range legacy.SecondaryConnect {
		if record == nil || len(record.RequestRaw) == 0 || record.ConnectionID == "" {
			return lifecycle.State{}, fmt.Errorf("invalid legacy record %d", i)
		}
		if _, exists := connectionIDs[record.ConnectionID]; exists {
			return lifecycle.State{}, fmt.Errorf("duplicate legacy connection %s", record.ConnectionID)
		}
		connectionIDs[record.ConnectionID] = struct{}{}
		var request rpc.ConnectRequest
		if err := proto.Unmarshal(record.RequestRaw, &request); err != nil {
			return lifecycle.State{}, fmt.Errorf("decode legacy record %d: %w", i, err)
		}
		if err := addLegacyRecord(&state, record, &request, cloneOwners); err != nil {
			return lifecycle.State{}, fmt.Errorf("convert legacy record %d: %w", i, err)
		}
	}
	if len(legacy.SecondaryConnect) > 0 {
		state.CurrentConnectionID = legacy.SecondaryConnect[0].ConnectionID
	}
	if err := lifecycle.ValidateState(state); err != nil {
		return lifecycle.State{}, err
	}
	return state, nil
}

func addLegacyRecord(state *lifecycle.State, record *legacyRecord, request *rpc.ConnectRequest, cloneOwners map[legacyCloneIdentity]string) error {
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: record.ConnectionID}
	if _, exists := state.Resources[connectionKey]; exists {
		return fmt.Errorf("duplicate legacy connection %s", record.ConnectionID)
	}
	managerNamespace := record.ManagerNamespace
	if managerNamespace == "" {
		managerNamespace = request.GetManagerNamespace()
	}
	if managerNamespace == "" {
		managerNamespace = record.WorkloadNamespace
	}
	if managerNamespace == "" {
		managerNamespace = request.GetNamespace()
	}
	if managerNamespace == "" {
		return errors.New("legacy connection has no manager namespace")
	}

	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: managerNamespace + "/" + config.ConfigMapPodTrafficManager}
	if _, exists := state.Resources[managerKey]; !exists {
		state.Resources[managerKey] = &lifecycle.ResourceRecord{
			Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive,
			Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
			ObjectRef: lifecycle.ObjectRef{Namespace: managerNamespace, Name: config.ConfigMapPodTrafficManager},
		}
	}

	connectionDomain, err := marshalDomainPayload("connection", ConnectionPayload{
		RequestRaw: bytes.Clone(record.RequestRaw), ManagerNamespace: record.ManagerNamespace,
		WorkloadNamespace: record.WorkloadNamespace, ExtraRouteInfo: routePayload(record.ExtraRouteInfo),
		OriginKubeconfigPath: record.OriginKubeconfigPath, Image: record.Image,
		ImagePullSecretName: record.ImagePullSecretName, OwnerID: record.OwnerID, ConnectionID: record.ConnectionID,
	})
	if err != nil {
		return err
	}
	state.Resources[connectionKey] = &lifecycle.ResourceRecord{
		Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey},
		Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate, DomainRef: connectionDomain,
	}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: record.ConnectionID}
	state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{
		Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: keyPointer(connectionKey),
		Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
	}

	if record.SocksListenAddr != "" || record.SocksEgress || request.GetEnableSocks() || request.GetSocksListen() != "" || request.GetSocksEgress() {
		listen := record.SocksListenAddr
		if listen == "" {
			listen = request.GetSocksListen()
		}
		socksDomain, err := marshalDomainPayload("socks", SocksPayload{SocksListenAddr: listen, SocksEgress: record.SocksEgress || request.GetSocksEgress()})
		if err != nil {
			return err
		}
		socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: record.ConnectionID}
		state.Resources[socksKey] = &lifecycle.ResourceRecord{
			Key: socksKey, Scope: lifecycle.ScopeDaemon, Owner: keyPointer(connectionKey),
			Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate, DomainRef: socksDomain,
		}
	}

	type sourceIdentity struct {
		namespace string
		source    string
	}
	sourceOwners := make(map[sourceIdentity]string)
	addSync := func(sync *legacySync, explicitSessionID string) error {
		syncNamespace := sync.WorkloadNamespace
		if syncNamespace == "" {
			syncNamespace = record.WorkloadNamespace
		}
		if syncNamespace == "" {
			syncNamespace = request.GetNamespace()
		}
		if syncNamespace == "" {
			return errors.New("legacy sync namespace is empty")
		}
		for _, source := range sync.Workloads {
			if source == "" {
				return errors.New("legacy sync source is empty")
			}
			sessionID := explicitSessionID
			if sessionID == "" {
				sessionID = lifecycle.StableID(record.ConnectionID, source)
			} else if len(sync.Workloads) > 1 {
				sessionID = lifecycle.StableID(explicitSessionID, source)
			}
			identity := sourceIdentity{namespace: syncNamespace, source: source}
			if previousOwner, exists := sourceOwners[identity]; exists {
				return fmt.Errorf("legacy sync source %s is owned by both %s and %s", source, previousOwner, sessionID)
			}
			sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
			if _, exists := state.Resources[sessionKey]; exists {
				return fmt.Errorf("duplicate legacy sync session %s", sessionID)
			}
			target, exists := sync.TargetWorkloadNames[source]
			if !exists || target == "" {
				return fmt.Errorf("legacy sync source %s has no clone target", source)
			}
			objectName, err := legacyObjectName(target)
			if err != nil {
				return err
			}
			cloneIdentity := legacyCloneIdentity{namespace: syncNamespace, target: target}
			if previousOwner, exists := cloneOwners[cloneIdentity]; exists {
				return fmt.Errorf("legacy clone %s/%s is owned by both %s and %s/%s", syncNamespace, target, previousOwner, record.ConnectionID, source)
			}
			cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
			routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
			cloneRef := lifecycle.ObjectRef{Namespace: syncNamespace, Name: target}
			syncDomain, err := marshalDomainPayload("sync", SyncPayload{
				WorkloadNamespace: sync.WorkloadNamespace, ManagerNamespace: sync.ManagerNamespace,
				Headers: maps.Clone(sync.Headers), Workloads: slices.Clone(sync.Workloads),
				ExtraRouteInfo: routePayload(sync.ExtraRouteInfo), TargetContainer: sync.TargetContainer,
				TargetImage: sync.TargetImage, TargetWorkloadNames: maps.Clone(sync.TargetWorkloadNames),
				OriginKubeconfigPath: sync.OriginKubeconfigPath, LocalDir: sync.LocalDir, RemoteDir: sync.RemoteDir,
				Source: source, SessionID: sessionID, CloneRef: cloneRef,
			})
			if err != nil {
				return err
			}
			state.Resources[sessionKey] = &lifecycle.ResourceRecord{
				Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: keyPointer(connectionKey),
				ObjectRef: lifecycle.ObjectRef{Namespace: syncNamespace, Name: source},
				Phase:     lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: cloneDomainRef(syncDomain),
			}
			state.Resources[cloneKey] = &lifecycle.ResourceRecord{
				Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: keyPointer(sessionKey),
				ObjectRef: lifecycle.ObjectRef{Namespace: syncNamespace, Name: objectName},
				Phase:     lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: cloneDomainRef(syncDomain),
			}
			state.Resources[routeKey] = &lifecycle.ResourceRecord{
				Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: keyPointer(sessionKey),
				Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey},
				Phase:    lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: cloneDomainRef(syncDomain),
			}
			sourceOwners[identity] = sessionID
			cloneOwners[cloneIdentity] = record.ConnectionID + "/" + source
		}
		return nil
	}

	if record.Sync != nil {
		if err := addSync(record.Sync, ""); err != nil {
			return err
		}
	}
	orderedSessions := slices.Clone(record.SyncSessions)
	for i, sync := range orderedSessions {
		if sync == nil {
			return fmt.Errorf("legacy sync session %d is empty", i)
		}
		if sync.SessionID == "" {
			return fmt.Errorf("legacy sync session %d has no session ID", i)
		}
	}
	slices.SortFunc(orderedSessions, func(a, b *legacySync) int { return strings.Compare(a.SessionID, b.SessionID) })
	for _, sync := range orderedSessions {
		if err := addSync(sync, sync.SessionID); err != nil {
			return err
		}
	}
	return nil
}

func legacyObjectName(target string) (string, error) {
	resource, name, found := strings.Cut(target, "/")
	if !found || resource == "" || name == "" || strings.Contains(name, "/") ||
		strings.TrimSpace(resource) != resource || strings.TrimSpace(name) != name {
		return "", fmt.Errorf("invalid legacy clone target %q: expected resource/name", target)
	}
	return name, nil
}

func cloneDomainRef(domain lifecycle.DomainRef) lifecycle.DomainRef {
	domain.Payload = bytes.Clone(domain.Payload)
	return domain
}

func routePayload(route legacyRoute) RoutePayload {
	return RoutePayload{ExtraCIDR: slices.Clone(route.ExtraCIDR), ExtraDomain: slices.Clone(route.ExtraDomain), ExtraNodeIP: route.ExtraNodeIP}
}

func keyPointer(key lifecycle.ResourceKey) *lifecycle.ResourceKey {
	return &key
}

func copyPrivateFile(sourcePath, destinationPath string) (err error) {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	if _, statErr := os.Lstat(destinationPath); statErr == nil {
		return verifyExistingLegacyBackup(sourcePath, destinationPath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}

	destination, err := os.CreateTemp(filepath.Dir(destinationPath), ".legacy-backup-*")
	if err != nil {
		return err
	}
	tempPath := destination.Name()
	defer func() {
		_ = destination.Close()
		_ = os.Remove(tempPath)
	}()
	if err = destination.Chmod(0600); err != nil {
		return fmt.Errorf("secure legacy backup: %w", err)
	}
	if _, err = io.Copy(destination, source); err != nil {
		return fmt.Errorf("copy legacy backup: %w", err)
	}
	if err = destination.Sync(); err != nil {
		return fmt.Errorf("sync legacy backup: %w", err)
	}
	if err = destination.Close(); err != nil {
		return fmt.Errorf("close legacy backup: %w", err)
	}
	// Hard-link publication is atomic and no-clobber on the same filesystem. The
	// temporary inode remains private while it is populated and is then unlinked.
	if err = os.Link(tempPath, destinationPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return verifyExistingLegacyBackup(sourcePath, destinationPath)
		}
		return fmt.Errorf("publish legacy backup: %w", err)
	}
	return nil
}

func verifyExistingLegacyBackup(sourcePath, destinationPath string) error {
	sourceContent, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	backupContent, err := os.ReadFile(destinationPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(sourceContent, backupContent) {
		return fmt.Errorf("legacy backup %s differs from source", destinationPath)
	}
	if err = os.Chmod(destinationPath, 0600); err != nil {
		return fmt.Errorf("secure legacy backup: %w", err)
	}
	return nil
}
