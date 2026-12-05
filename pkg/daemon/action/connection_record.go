package action

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// connectionRecord is the historical on-disk JSON contract, independent of the
// runtime session. Replay uses RequestRaw and OwnerID; the remaining configuration
// is retained for compatibility with existing files and consumers.
type connectionRecord struct {
	RequestRaw           []byte `json:"RequestRaw,omitempty"`
	ManagerNamespace     string
	WorkloadNamespace    string
	ExtraRouteInfo       routeRecord
	OriginKubeconfigPath string
	Image                string
	ImagePullSecretName  string
	OwnerID              string `json:"OwnerID,omitempty"`
	ConnectionID         string
	Sync                 *syncRecord
	SyncSessions         []*syncRecord `json:"SyncSessions,omitempty"`
	SocksListenAddr      string        `json:"SocksListenAddr,omitempty"`
	SocksEgress          bool          `json:"SocksEgress,omitempty"`
}

type routeRecord struct {
	ExtraCIDR   []string
	ExtraDomain []string
	ExtraNodeIP bool
}

// syncRecord deliberately contains only serializable sync identity and configuration,
// never SyncOptions, its Kubernetes clients, lifecycle or runtime implementation.
type syncRecord struct {
	SessionID            string `json:"SessionID,omitempty"`
	WorkloadNamespace    string
	ManagerNamespace     string
	Headers              map[string]string
	Workloads            []string
	ExtraRouteInfo       routeRecord
	TargetContainer      string
	TargetImage          string
	TargetWorkloadNames  map[string]string
	OriginKubeconfigPath string
	LocalDir             string
	RemoteDir            string
}

func recordRoute(route handler.ExtraRouteInfo) routeRecord {
	return routeRecord{ExtraCIDR: slices.Clone(route.ExtraCIDR), ExtraDomain: slices.Clone(route.ExtraDomain), ExtraNodeIP: route.ExtraNodeIP}
}

func syncOptionsFromRecord(record *syncRecord) *handler.SyncOptions {
	return &handler.SyncOptions{
		WorkloadNamespace: record.WorkloadNamespace,
		Headers:           maps.Clone(record.Headers),
		Workloads:         slices.Clone(record.Workloads),
		ExtraRouteInfo: handler.ExtraRouteInfo{
			ExtraCIDR: slices.Clone(record.ExtraRouteInfo.ExtraCIDR), ExtraDomain: slices.Clone(record.ExtraRouteInfo.ExtraDomain), ExtraNodeIP: record.ExtraRouteInfo.ExtraNodeIP,
		},
		TargetContainer: record.TargetContainer, TargetImage: record.TargetImage, TargetWorkloadNames: maps.Clone(record.TargetWorkloadNames),
		OriginKubeconfigPath: record.OriginKubeconfigPath, LocalDir: record.LocalDir, RemoteDir: record.RemoteDir,
	}
}

func syncMetadataFromRecord(record *connectionRecord) (map[string]*handler.SyncOptions, error) {
	result := make(map[string]*handler.SyncOptions)
	type sourceIdentity struct {
		namespace string
		source    string
	}
	sourceOwners := make(map[sourceIdentity]string)
	claimSource := func(namespace, source, sessionID string) error {
		if source == "" {
			return fmt.Errorf("connection %s contains an empty sync source", record.ConnectionID)
		}
		if namespace == "" {
			namespace = record.WorkloadNamespace
		}
		identity := sourceIdentity{namespace: namespace, source: source}
		if previous, exists := sourceOwners[identity]; exists {
			return fmt.Errorf("sync source %s is owned by both %s and %s", source, previous, sessionID)
		}
		sourceOwners[identity] = sessionID
		return nil
	}

	if historical := record.Sync; historical != nil {
		if len(historical.Workloads) == 0 {
			return nil, fmt.Errorf("connection %s historical sync has no sources", record.ConnectionID)
		}
		for _, source := range historical.Workloads {
			sessionID := lifecycle.StableID(record.ConnectionID, source)
			if _, exists := result[sessionID]; exists {
				return nil, fmt.Errorf("duplicate sync session %s", sessionID)
			}
			if err := claimSource(historical.WorkloadNamespace, source, sessionID); err != nil {
				return nil, err
			}
			options := syncOptionsFromRecord(historical)
			options.Workloads = []string{source}
			options.TargetWorkloadNames = map[string]string{source: historical.TargetWorkloadNames[source]}
			result[sessionID] = options
		}
	}

	ordered := slices.Clone(record.SyncSessions)
	for i, sync := range ordered {
		if sync == nil {
			return nil, fmt.Errorf("connection %s contains an empty sync session", record.ConnectionID)
		}
		if sync.SessionID == "" {
			return nil, fmt.Errorf("connection %s sync session %d has no session ID", record.ConnectionID, i)
		}
	}
	slices.SortFunc(ordered, func(a, b *syncRecord) int { return strings.Compare(a.SessionID, b.SessionID) })
	for _, sync := range ordered {
		if _, exists := result[sync.SessionID]; exists {
			return nil, fmt.Errorf("duplicate sync session %s", sync.SessionID)
		}
		for _, source := range sync.Workloads {
			if err := claimSource(sync.WorkloadNamespace, source, sync.SessionID); err != nil {
				return nil, err
			}
		}
		result[sync.SessionID] = syncOptionsFromRecord(sync)
	}
	return result, nil
}

func recordConnection(c *handler.ConnectOptions) *connectionRecord {
	record := &connectionRecord{
		RequestRaw: c.GetRequestRaw(), ManagerNamespace: c.ManagerNamespace,
		WorkloadNamespace: c.WorkloadNamespace, ExtraRouteInfo: recordRoute(c.ExtraRouteInfo),
		OriginKubeconfigPath: c.OriginKubeconfigPath, Image: c.Image, ImagePullSecretName: c.ImagePullSecretName,
		OwnerID: c.OwnerID, ConnectionID: c.ConnectionID, SocksListenAddr: c.GetSocksListenAddr(), SocksEgress: c.GetSocksEgress(),
	}
	sessions := c.GetSyncSessions()
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		s := sessions[id]
		if s == nil {
			continue
		}
		record.SyncSessions = append(record.SyncSessions, &syncRecord{
			SessionID: id, WorkloadNamespace: s.WorkloadNamespace, ManagerNamespace: c.ManagerNamespace,
			Headers: maps.Clone(s.Headers), Workloads: slices.Clone(s.Workloads), ExtraRouteInfo: recordRoute(s.ExtraRouteInfo),
			TargetContainer: s.TargetContainer, TargetImage: s.TargetImage, TargetWorkloadNames: maps.Clone(s.TargetWorkloadNames),
			OriginKubeconfigPath: s.OriginKubeconfigPath, LocalDir: s.LocalDir, RemoteDir: s.RemoteDir,
		})
	}
	return record
}
