package action

import (
	"maps"
	"slices"

	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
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
