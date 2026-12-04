package lifecyclestore

import (
	"encoding/json"

	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// RoutePayload preserves the route settings from the legacy connection format.
type RoutePayload struct {
	ExtraCIDR   []string `json:"ExtraCIDR"`
	ExtraDomain []string `json:"ExtraDomain"`
	ExtraNodeIP bool     `json:"ExtraNodeIP"`
}

// RouteRulePayload identifies one dynamic route and the root TUN operation.
type RouteRulePayload struct {
	CIDR   string `json:"CIDR"`
	Device string `json:"Device"`
}

// ConnectionPayload contains the control-plane settings needed to replay a connection.
type ConnectionPayload struct {
	RequestRaw           []byte       `json:"RequestRaw,omitempty"`
	ManagerNamespace     string       `json:"ManagerNamespace"`
	WorkloadNamespace    string       `json:"WorkloadNamespace"`
	ExtraRouteInfo       RoutePayload `json:"ExtraRouteInfo"`
	OriginKubeconfigPath string       `json:"OriginKubeconfigPath"`
	Image                string       `json:"Image"`
	ImagePullSecretName  string       `json:"ImagePullSecretName"`
	OwnerID              string       `json:"OwnerID,omitempty"`
	ConnectionID         string       `json:"ConnectionID"`
}

// SyncPayload preserves the legacy sync configuration and adds per-source identity.
type SyncPayload struct {
	WorkloadNamespace    string              `json:"WorkloadNamespace"`
	ManagerNamespace     string              `json:"ManagerNamespace"`
	Headers              map[string]string   `json:"Headers"`
	Workloads            []string            `json:"Workloads"`
	ExtraRouteInfo       RoutePayload        `json:"ExtraRouteInfo"`
	TargetContainer      string              `json:"TargetContainer"`
	TargetImage          string              `json:"TargetImage"`
	TargetWorkloadNames  map[string]string   `json:"TargetWorkloadNames"`
	OriginKubeconfigPath string              `json:"OriginKubeconfigPath"`
	LocalDir             string              `json:"LocalDir"`
	RemoteDir            string              `json:"RemoteDir"`
	Source               string              `json:"Source,omitempty"`
	SourceUID            string              `json:"SourceUID,omitempty"`
	SessionID            string              `json:"SessionID,omitempty"`
	CloneRef             lifecycle.ObjectRef `json:"CloneRef,omitempty"`
}

// SocksPayload contains the managed proxy settings from the legacy connection format.
type SocksPayload struct {
	SocksListenAddr string `json:"SocksListenAddr,omitempty"`
	SocksEgress     bool   `json:"SocksEgress,omitempty"`
}

func marshalDomainPayload(domainType string, payload any) (lifecycle.DomainRef, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return lifecycle.DomainRef{}, err
	}
	return lifecycle.DomainRef{Type: domainType, Version: 1, Payload: raw}, nil
}
