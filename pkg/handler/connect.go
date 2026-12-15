package handler

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/discovery"
	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/manager"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// ConnectOptions holds all state for a user-daemon (control-plane) kubevpn connection session.
// It is the type stored in svr.connections when IsSudo=false.
//
// Type alias ControlSession = ConnectOptions is provided for semantic clarity.
// All existing code that uses ConnectOptions continues to compile unchanged.
type ConnectOptions struct {
	SessionBase

	// Copied into action.connectionRecord for daemon restart replay.
	RequestRaw   []byte `json:"RequestRaw,omitempty"`
	requestRawMu sync.RWMutex

	// Identity: set from the incoming ConnectRequest and persisted (json tags).
	ManagerNamespace     string
	WorkloadNamespace    string
	ExtraRouteInfo       ExtraRouteInfo
	OriginKubeconfigPath string
	Image                string
	ImagePullSecretName  string
	ManagerDebug         bool   `json:"-"` // Debug intent is persisted in RequestRaw.Level.
	OwnerID              string `json:"OwnerID,omitempty"`
	ConnectionID         string

	// Control-plane only: SSH jump host IPs (added to API server IPs at CIDR detection).
	SshHosts []net.IP `json:"-"`

	// Control-plane only: independent file sync sessions keyed by session ID.
	syncMu       sync.RWMutex
	SyncSessions map[string]*SyncOptions

	// Control-plane only: user-daemon-managed local SOCKS5 proxy for this connection.
	// Persisted so status can report them and daemon-restart replay reflects them. The
	// listener is owned by a replaceable cleanup function and recreated from RequestRaw,
	// so no live handle is stored here.
	SocksListenAddr string `json:"SocksListenAddr,omitempty"`
	SocksEgress     bool   `json:"SocksEgress,omitempty"`
	socksMu         sync.RWMutex
	socksGeneration uint64
	socksStop       func()
}

// GetRequestRaw returns a detached replay request snapshot.
func (c *ConnectOptions) GetRequestRaw() []byte {
	c.requestRawMu.RLock()
	defer c.requestRawMu.RUnlock()
	return slices.Clone(c.RequestRaw)
}

// SetRequestRaw replaces the replay request when retained control options change.
func (c *ConnectOptions) SetRequestRaw(raw []byte) {
	c.requestRawMu.Lock()
	defer c.requestRawMu.Unlock()
	c.RequestRaw = slices.Clone(raw)
}

// GetClusterName provides identity without exposing the Kubernetes factory.
func (c *ConnectOptions) GetClusterName() string { return util.GetKubeconfigCluster(c.factory) }

// StatusSnapshot copies presentation data while the session retains cache ownership.
func (c *ConnectOptions) StatusSnapshot(ctx context.Context) (SessionStatus, error) {
	if err := c.RefreshConfigMapCache(ctx); err != nil {
		// A manager can be replaced while the session is alive. If the cached
		// namespace no longer has a ConfigMap, re-resolve it instead of serving
		// stale proxy state forever.
		if namespace, detectErr := manager.DetectManagerNamespace(ctx, c.factory, c.WorkloadNamespace); detectErr == nil && namespace != "" && namespace != c.ManagerNamespace {
			c.getConfigMapStore().Stop()
			c.ManagerNamespace = namespace
			c.configMapStore = newConfigMapStore(c.clientset, namespace)
			_ = c.RefreshConfigMapCache(ctx)
		}
	}
	cm, err := c.getConfigMapStore().GetConfigMap(ctx)
	var status SessionStatus
	if cm != nil {
		status.Envoy = cm.Data[config.KeyEnvoy]
	}
	sessions := c.GetSyncSessions()
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		s := sessions[id]
		if s == nil {
			continue
		}
		status.Syncs = append(status.Syncs, SyncStatus{
			WorkloadNamespace: s.WorkloadNamespace,
			Workloads:         slices.Clone(s.Workloads), RequestWorkloads: slices.Clone(s.RequestWorkloads), Headers: maps.Clone(s.Headers),
			TargetWorkloadNames: maps.Clone(s.TargetWorkloadNames), SyncthingGUIAddr: s.GetSyncthingGUIAddr(),
		})
	}
	return status, err
}

// GetSocksListenAddr returns the listen address of the managed SOCKS5 proxy, or "" if none.
func (c *ConnectOptions) GetSocksListenAddr() string {
	c.socksMu.RLock()
	defer c.socksMu.RUnlock()
	return c.SocksListenAddr
}

// GetSocksEgress reports whether the managed SOCKS5 proxy runs in host-direct egress mode.
func (c *ConnectOptions) GetSocksEgress() bool {
	c.socksMu.RLock()
	defer c.socksMu.RUnlock()
	return c.SocksEgress
}

// SetSocksState publishes a running listener and returns its generation. The
// generation prevents an old serve goroutine from clearing a replacement's state.
func (c *ConnectOptions) SetSocksState(listen string, egress bool) uint64 {
	c.socksMu.Lock()
	defer c.socksMu.Unlock()
	c.socksGeneration++
	c.SocksListenAddr = listen
	c.SocksEgress = egress
	return c.socksGeneration
}

// ReplaceSocksStop swaps the current listener cleanup owner and retires the
// previous listener without accumulating rollback closures across reconnects.
func (c *ConnectOptions) ReplaceSocksStop(stop func()) {
	c.socksMu.Lock()
	previous := c.socksStop
	c.socksStop = stop
	c.socksMu.Unlock()
	if previous != nil {
		previous()
	}
}

func (c *ConnectOptions) stopSocks() { c.ReplaceSocksStop(nil) }

// ClearSocksState clears listen only if generation is still current.
func (c *ConnectOptions) ClearSocksState(generation uint64) {
	c.socksMu.Lock()
	defer c.socksMu.Unlock()
	if c.socksGeneration == generation {
		c.SocksListenAddr = ""
	}
}

// InitClient initializes the Kubernetes clientset, REST client, and config from the given factory.
func (c *ConnectOptions) InitClient(f cmdutil.Factory) error {
	var err error
	c.ManagerNamespace, err = c.K8sClient.InitClient(f)
	return err
}

// Context is a stub on the control-plane session (ConnectOptions/ControlSession).
// The data-plane context lives in DataSession; this returns nil for all user-daemon instances.
func (c *ConnectOptions) Context() context.Context {
	return nil
}

// GetConnectionID returns the connection identifier (namespace UID suffix) for this session.
func (c *ConnectOptions) GetConnectionID() string {
	if c == nil {
		return ""
	}
	return c.ConnectionID
}

// GetManagerNamespace returns the namespace where the traffic manager is deployed.
func (c *ConnectOptions) GetManagerNamespace() string {
	return c.ManagerNamespace
}

// GetWorkloadNamespace returns the user workload namespace for this connection.
func (c *ConnectOptions) GetWorkloadNamespace() string {
	return c.WorkloadNamespace
}

// GetOwnerID returns the OwnerID field.
func (c *ConnectOptions) GetOwnerID() string {
	if c == nil {
		return ""
	}
	return c.OwnerID
}

// GetOriginKubeconfigPath returns the original kubeconfig file path.
func (c *ConnectOptions) GetOriginKubeconfigPath() string {
	return c.OriginKubeconfigPath
}

// GetExtraCIDR returns the extra CIDR strings configured for this connection.
func (c *ConnectOptions) GetExtraCIDR() []string {
	return c.ExtraRouteInfo.ExtraCIDR
}

// GetRunningPodList returns the running traffic manager pods in the manager namespace.
func (c *ConnectOptions) GetRunningPodList(ctx context.Context) ([]v1.Pod, error) {
	return c.SessionBase.GetRunningPodList(ctx, c.ManagerNamespace)
}

// getConfigMapStore returns the ConfigMapStore, creating it lazily on first access.
// This must be lazy because ManagerNamespace may be updated by detectAndSetManagerNamespace
// after InitClient returns (user daemon path).
func (c *ConnectOptions) getConfigMapStore() *ConfigMapStore {
	return c.SessionBase.getConfigMapStore(c.ManagerNamespace)
}

// Set updates a key-value pair in the traffic manager ConfigMap.
func (c *ConnectOptions) Set(ctx context.Context, key, value string) error {
	return c.getConfigMapStore().Set(ctx, key, value)
}

// Get retrieves a value by key from the traffic manager ConfigMap via the informer cache.
func (c *ConnectOptions) Get(ctx context.Context, key string) (string, error) {
	return c.getConfigMapStore().Get(ctx, key)
}

// EnsureConfigMapSynced warms the traffic manager ConfigMap informer at connection
// establishment so later reads are cache-served (the store has no live-API fallback).
func (c *ConnectOptions) EnsureConfigMapSynced(ctx context.Context) error {
	return c.getConfigMapStore().EnsureSynced(ctx)
}

func (c *ConnectOptions) RefreshConfigMapCache(ctx context.Context) error {
	return c.getConfigMapStore().Refresh(ctx)
}

// GetConfigMapInformer returns a shared informer for the traffic manager ConfigMap.
// Created once on first call, then reused. Thread-safe via sync.Once.
// Must be called after InitClient.
func (c *ConnectOptions) GetConfigMapInformer() cache.SharedInformer {
	return c.getConfigMapStore().GetInformer()
}

// GetSyncSessions returns a detached map of the connection's sync sessions.
func (c *ConnectOptions) GetSyncSessions() map[string]*SyncOptions {
	c.syncMu.RLock()
	defer c.syncMu.RUnlock()
	out := make(map[string]*SyncOptions, len(c.SyncSessions))
	for id, opts := range c.SyncSessions {
		out[id] = opts
	}
	return out
}

// SetSyncSession stores an independent sync session by its stable session ID.
func (c *ConnectOptions) SetSyncSession(id string, opts *SyncOptions) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if c.SyncSessions == nil {
		c.SyncSessions = map[string]*SyncOptions{}
	}
	c.SyncSessions[id] = opts
}

// RemoveSyncSession removes only the selected sync session.
func (c *ConnectOptions) RemoveSyncSession(id string) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	delete(c.SyncSessions, id)
}

// CreateRemoteInboundPod attaches workloads to node-boundary agents for inbound
// traffic interception. The manager writes all desired state server-side; there
// is no local sidecar fallback.
func (c *ConnectOptions) CreateRemoteInboundPod(ctx context.Context, namespace string, workloads []string, headers map[string]string, portMap []string, image string, localTunIPv4, localTunIPv6 string) error {
	if localTunIPv4 == "" {
		return fmt.Errorf("local tun IPv4 is empty")
	}
	if err := c.createRemoteInboundViaManager(ctx, namespace, headers, portMap, image, localTunIPv4, localTunIPv6, workloads); err != nil {
		return fmt.Errorf("%w: %w", err, config.ErrEnvoyInject)
	}
	// The server-side inject just wrote envoy rules to the ConfigMap. Refresh the
	// informer cache so the next status query sees ProxyList immediately, without
	// waiting for the asynchronous watch event to propagate.
	_ = c.getConfigMapStore().Refresh(ctx)
	return nil
}

// CreateOutboundPod ensures the traffic manager pod exists and is ready.
// This is a control-plane responsibility and should be called from the user daemon
// before calling the sudo daemon, so the TunConfigService is available for IP allocation.
func (c *ConnectOptions) CreateOutboundPod(ctx context.Context) error {
	return manager.Ensure(ctx, manager.Config{
		Clientset: c.clientset, ManagerNamespace: c.ManagerNamespace,
		WorkloadNamespace: c.WorkloadNamespace, Image: c.Image, ImagePullSecretName: c.ImagePullSecretName,
		Debug: c.ManagerDebug,
	})
}

func dedupAndFilterCIDRs(cidrs []*net.IPNet, apiServerIPs []net.IP) []*net.IPNet {
	return discovery.RemoveCIDRsContainingIPs(discovery.RemoveLargerOverlappingCIDRs(cidrs), apiServerIPs)
}

// parseCachedCIDRs parses a space-separated CIDR string (from ConfigMap cache)
// and returns the parsed CIDRs after dedup and API server IP filtering.
func parseCachedCIDRs(ipPoolStr string, apiServerIPs []net.IP) []*net.IPNet {
	var cidrs []*net.IPNet
	for _, s := range strings.Split(ipPoolStr, " ") {
		_, cidr, _ := net.ParseCIDR(s)
		if cidr != nil {
			cidrs = append(cidrs, cidr)
		}
	}
	return dedupAndFilterCIDRs(cidrs, apiServerIPs)
}

// encodeCIDRs serializes CIDRs into a deduplicated space-separated string for ConfigMap storage.
func encodeCIDRs(cidrs []*net.IPNet) string {
	s := sets.New[string]()
	for _, cidr := range cidrs {
		s.Insert(cidr.String())
	}
	return strings.Join(s.UnsortedList(), " ")
}
