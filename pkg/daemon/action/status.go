package action

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

const (
	StatusOk        = "connected"
	StatusFailed    = "disconnected"
	StatusUnhealthy = "unhealthy"
)

type querySudoHealthKey struct{}

func withQuerySudoHealth(ctx context.Context, ips map[string]tunIP) context.Context {
	return context.WithValue(ctx, querySudoHealthKey{}, ips)
}

func querySudoHealth(ctx context.Context, svr *Server) map[string]tunIP {
	if ips, ok := ctx.Value(querySudoHealthKey{}).(map[string]tunIP); ok {
		return ips
	}
	return svr.sudoHealthSnapshot(ctx)
}

// Status handles the Status RPC, reporting connection and proxy state.
func (svr *Server) Status(ctx context.Context, req *rpc.StatusRequest) (*rpc.StatusResponse, error) {
	var ips map[string]tunIP
	if !svr.IsSudo {
		ips = svr.sudoHealthSnapshot(ctx)
		ctx = withQuerySudoHealth(ctx, ips)
	}

	if len(req.ConnectionIDs) != 0 {
		matched, currentID := svr.registry.filter(req.ConnectionIDs)

		var list []*rpc.Status
		var lock = &sync.Mutex{}
		wg := sync.WaitGroup{}
		for _, options := range matched {
			wg.Add(1)
			go func(options handler.Connection) {
				defer wg.Done()
				result := svr.buildConnectionStatus(ctx, options, ips)
				var err error
				result.ProxyList, result.SyncList, err = buildProxyAndSyncStatus(ctx, options)
				if err != nil {
					// Proxy/sync rendering failure is a ConfigMap-read issue, not a data-plane
					// liveness signal — log it but leave the (heartbeat-based) status intact.
					plog.G(ctx).Errorf("Error generating proxy/sync status: %v", err)
				}
				lock.Lock()
				list = append(list, result)
				lock.Unlock()
			}(options)
		}
		wg.Wait()
		list, currentID = svr.mergeStoreOnlyConnectionStatus(list, currentID, req.ConnectionIDs)
		return &rpc.StatusResponse{List: list, CurrentConnectionID: currentID}, nil
	}

	snapshot, currentID := svr.registry.snapshot()

	wg := sync.WaitGroup{}
	wg.Add(len(snapshot))
	list := make([]*rpc.Status, len(snapshot))
	for i, options := range snapshot {
		go func(i int, options handler.Connection) {
			defer wg.Done()
			result := svr.buildConnectionStatus(ctx, options, ips)
			var err error
			result.ProxyList, result.SyncList, err = buildProxyAndSyncStatus(ctx, options)
			if err != nil {
				plog.G(ctx).Errorf("Error generating status: %v", err)
				if result.Status != StatusFailed && (result.LifecyclePhase == "" || result.LifecyclePhase == string(lifecycle.PhaseActive)) {
					result.Status = StatusUnhealthy
				}
			}
			list[i] = result
		}(i, options)
	}
	wg.Wait()
	list, currentID = svr.mergeStoreOnlyConnectionStatus(list, currentID, nil)
	return &rpc.StatusResponse{List: list, CurrentConnectionID: currentID}, nil
}

// mergeStoreOnlyConnectionStatus preserves retry visibility after failed replay.
// Store-only entries never invoke runtime adapters or recover resources.
func (svr *Server) mergeStoreOnlyConnectionStatus(list []*rpc.Status, currentID string, requested []string) ([]*rpc.Status, string) {
	if svr.IsSudo || svr.resourceStore == nil {
		return list, currentID
	}
	state := svr.resourceStore.Snapshot()
	if currentID == "" {
		currentID = state.CurrentConnectionID
	}
	selected := map[string]struct{}{}
	for _, id := range requested {
		selected[id] = struct{}{}
	}
	present := map[string]struct{}{}
	for _, entry := range list {
		present[entry.GetConnectionID()] = struct{}{}
	}
	for _, key := range state.SortedKeys() {
		record := state.Resources[key]
		if key.Kind != lifecycle.KindConnection || record == nil || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		if _, ok := present[key.ID]; ok {
			continue
		}
		if len(selected) != 0 {
			if _, ok := selected[key.ID]; !ok {
				continue
			}
		}
		entry := &rpc.Status{ConnectionID: key.ID, Status: StatusFailed, Health: string(record.Health)}
		if entry.Health == "" {
			entry.Health = string(lifecycle.HealthUnknown)
		}
		if record.DomainRef.Type == "connection" {
			var payload lifecyclestore.ConnectionPayload
			if json.Unmarshal(record.DomainRef.Payload, &payload) == nil {
				entry.Namespace = payload.WorkloadNamespace
				entry.Kubeconfig = payload.OriginKubeconfigPath
			}
		}
		applyConnectionResourceStatus(entry, record)
		list = append(list, entry)
	}
	return list, currentID
}

func resolveTunIP(connect handler.Connection, ips map[string]tunIP) (v4, v6 string) {
	if ips != nil {
		if ip, ok := ips[connect.GetConnectionID()]; ok {
			return ip.v4, ip.v6
		}
		// Connection ID not found in sudo snapshot - log ambiguity for debugging
		if len(ips) > 0 {
			// Build a string of available connection IDs for debugging
			var connIDs []string
			for id := range ips {
				connIDs = append(connIDs, id)
			}
			// We don't have ctx here, so this is only for debugging via caller logs
			// The caller will handle the missing IP appropriately
		}
	}
	// GetLocalTunIP is data-plane-only (DataPlane). The user daemon returns above
	// via the sudo snapshot; only the root daemon reaches here, where connect is a
	// *DataSession satisfying DataPlane. The comma-ok fallback to empty preserves
	// the old control-plane stub behavior if this is ever reached there.
	if dp, ok := connect.(handler.DataPlane); ok {
		return dp.GetLocalTunIP()
	}
	return "", ""
}

// heartbeatStaleThreshold is how long without an echo reply before the data plane is
// considered unhealthy: 1.5 × the heartbeat interval tolerates one missed beat's jitter.
var heartbeatStaleThreshold = config.KeepAliveTime * 3 / 2

// deriveConnectionStatus maps TUN presence and the local data-plane heartbeat into the reported
// status. It is computed in the sudo daemon, which owns the TUN and observes the heartbeat replies:
//
//	no TUN device                        -> disconnected
//	TUN up but heartbeat stale / never   -> unhealthy
//	TUN up, heartbeat fresh              -> connected
//
// The heartbeat echo reply is the end-to-end data-plane liveness signal (reachability to the server
// gateway); it also drives the port-forward black-hole watchdog, so a dead tunnel goes stale here.
func deriveConnectionStatus(tunUp bool, lastHeartbeat time.Time) string {
	if !tunUp {
		return StatusFailed
	}
	if lastHeartbeat.IsZero() || time.Since(lastHeartbeat) > heartbeatStaleThreshold {
		return StatusUnhealthy
	}
	return StatusOk
}

// resolveStatus returns the data-plane status verdict. The user daemon reuses the verdict the
// sudo daemon already computed (carried in the Status string via getSudoTunIPs); the sudo daemon
// computes it locally from its TUN + heartbeat. Mirrors resolveTunIP's user/sudo split.
func resolveStatus(connect handler.Connection, ips map[string]tunIP, tunUp bool) string {
	var connectionID string
	if connect != nil {
		connectionID = connect.GetConnectionID()
	}
	if ips != nil {
		if ip, ok := ips[connectionID]; ok {
			return ip.status
		}
		// User daemon, but the sudo daemon has no such connection: data plane is down.
		return StatusFailed
	}
	if connect == nil {
		return deriveConnectionStatus(tunUp, time.Time{})
	}
	// GetLastHeartbeat is data-plane-only (DataPlane). The root daemon owns the
	// heartbeat; the user daemon returns above via the sudo snapshot. Falling back
	// to the zero time preserves the old control-plane stub behavior.
	if dp, ok := connect.(handler.DataPlane); ok {
		// A terminal session can still have a TUN while joined cleanup runs.
		// Heartbeat staleness alone is not terminal: live recovery stays unhealthy.
		if sessionCtx := dp.Context(); sessionCtx != nil && sessionCtx.Err() != nil {
			return StatusFailed
		}
		lastHeartbeat := dp.GetLastHeartbeat()
		if status := deriveConnectionStatus(tunUp, lastHeartbeat); status == StatusUnhealthy {
			plog.G(context.Background()).Debugf("Connection %s is unhealthy: tunUp=%v lastHeartbeat=%s age=%s", connectionID, tunUp, lastHeartbeat, time.Since(lastHeartbeat))
			return status
		}
		return StatusOk
	}
	return deriveConnectionStatus(tunUp, time.Time{})
}

// buildConnectionStatus merges a fresh, non-persisted observation into the
// stored connection record used to render this response.
func (svr *Server) buildConnectionStatus(ctx context.Context, connect handler.Connection, ips map[string]tunIP) *rpc.Status {
	var record *lifecycle.ResourceRecord
	if svr.resourceStore != nil {
		key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connect.GetConnectionID()}
		record = svr.resourceStore.Snapshot().Resources[key]
		if record != nil && svr.resources != nil {
			observation, err := svr.resources.Observe(ctx, key)
			if err != nil {
				plog.G(ctx).Debugf("Observe connection %s for status: %v", key.ID, err)
			} else {
				if observation.Health != "" {
					record.Health = observation.Health
				}
				if !observation.ObjectRef.IsZero() {
					record.ObjectRef = observation.ObjectRef
				}
				if observation.Revision != 0 {
					record.Revision = observation.Revision
				}
				result := buildConnectionStatus(connect, ips, record)
				for name, value := range observation.Attributes {
					if result.ResourceRefs == nil {
						result.ResourceRefs = map[string]string{}
					}
					result.ResourceRefs[name] = value
				}
				return result
			}
		}
	}
	return buildConnectionStatus(connect, ips, record)
}

func buildConnectionStatus(connect handler.Connection, ips map[string]tunIP, record *lifecycle.ResourceRecord) *rpc.Status {
	v4, v6 := resolveTunIP(connect, ips)
	tunName := ""
	var tunIPs []net.IP
	if v4 != "" {
		tunIPs = append(tunIPs, net.ParseIP(v4))
	}
	if v6 != "" {
		tunIPs = append(tunIPs, net.ParseIP(v6))
	}
	if len(tunIPs) > 0 {
		if dev, err := netutil.GetTunDevice(tunIPs...); err == nil {
			tunName = dev.Name
		}
	}

	info := rpc.Status{
		ConnectionID: connect.GetConnectionID(),
		Cluster:      connect.GetClusterName(),
		Kubeconfig:   connect.GetOriginKubeconfigPath(),
		Namespace:    connect.GetWorkloadNamespace(),
		Status:       resolveStatus(connect, ips, tunName != ""),
		Netif:        tunName,
		IPv4:         v4,
		IPv6:         v6,
	}
	if pc, ok := connect.(handler.ProxyController); ok {
		info.SocksListenAddr = pc.GetSocksListenAddr()
		info.SocksEgress = pc.GetSocksEgress()
	}
	applyConnectionResourceStatus(&info, record)
	return &info
}

func applyConnectionResourceStatus(info *rpc.Status, record *lifecycle.ResourceRecord) {
	if info == nil || record == nil {
		return
	}
	info.LifecyclePhase = string(record.Phase)
	info.Health = string(record.Health)
	info.LastError = record.LastError
	info.ResourceRefs = resourceReferenceFields(record)
	switch record.Phase {
	case lifecycle.PhaseCreating:
		info.Status = "creating"
	case lifecycle.PhaseDeleting:
		info.Status = "deleting"
	case lifecycle.PhaseCleanupPending:
		info.Status = "cleanup-pending"
	case lifecycle.PhaseRemoved:
		info.Status = StatusFailed
	}
}

func resourceReferenceFields(record *lifecycle.ResourceRecord) map[string]string {
	if record == nil {
		return nil
	}
	refs := make(map[string]string)
	if record.Key.Kind != "" {
		refs["Kind"] = string(record.Key.Kind)
	}
	if record.Key.ID != "" {
		refs["ID"] = record.Key.ID
	}
	if record.ObjectRef.Namespace != "" {
		refs["Namespace"] = record.ObjectRef.Namespace
	}
	if record.ObjectRef.Name != "" {
		refs["Name"] = record.ObjectRef.Name
	}
	if record.ObjectRef.UID != "" {
		refs["UID"] = record.ObjectRef.UID
	}
	if record.ObjectRef.Path != "" {
		refs["Path"] = record.ObjectRef.Path
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

func buildProxyAndSyncStatus(ctx context.Context, connect handler.Connection) ([]*rpc.Proxy, []*rpc.Sync, error) {
	var proxyList []*rpc.Proxy
	snapshot, err := connect.StatusSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	if snapshot.Envoy != "" {
		v := make([]*controlplane.Virtual, 0)
		if err := yaml.Unmarshal([]byte(snapshot.Envoy), &v); err != nil {
			return nil, nil, err
		}
		for _, virtual := range v {
			// deployments.apps.ry-server --> deployments.apps/ry-server
			virtual.UID = util.ConvertUIDToWorkload(virtual.UID)
			var proxyRule []*rpc.ProxyRule
			for _, rule := range virtual.Rules {
				proxyRule = append(proxyRule, &rpc.ProxyRule{
					Headers:       rule.Headers,
					LocalTunIPv4:  rule.LocalTunIPv4,
					LocalTunIPv6:  rule.LocalTunIPv6,
					CurrentDevice: rule.SyncTarget == nil && rule.OwnerID == connect.GetOwnerID(),
					PortMap:       portMapToLocalPorts(rule),
				})
			}
			proxyList = append(proxyList, &rpc.Proxy{
				ConnectionID: connect.GetConnectionID(),
				Cluster:      connect.GetClusterName(),
				Kubeconfig:   connect.GetOriginKubeconfigPath(),
				Namespace:    virtual.Namespace,
				Workload:     virtual.UID,
				RuleList:     proxyRule,
			})
		}
	}
	var syncList []*rpc.Sync
	for _, sync := range snapshot.Syncs {
		var connectionID, cluster, kubeconfig string
		namespace := sync.WorkloadNamespace
		if connect != nil {
			connectionID = connect.GetConnectionID()
			cluster = connect.GetClusterName()
			kubeconfig = connect.GetOriginKubeconfigPath()
			if namespace == "" {
				namespace = connect.GetWorkloadNamespace()
			}
		}
		rules := make([]*rpc.SyncRule, 0, len(sync.Workloads))
		for _, workload := range sync.Workloads {
			rules = append(rules, &rpc.SyncRule{Headers: sync.Headers, DstWorkload: sync.TargetWorkloadNames[workload]})
		}
		presented := sync.RequestWorkloads
		if len(presented) == 0 {
			presented = sync.Workloads
		}
		syncList = append(syncList, &rpc.Sync{
			ConnectionID: connectionID, Cluster: cluster, Kubeconfig: kubeconfig, Namespace: namespace,
			Workload: strings.Join(presented, ","), SyncthingGUIAddr: sync.SyncthingGUIAddr, RuleList: rules,
		})
	}

	return proxyList, syncList, nil
}

// portMapToLocalPorts extracts containerPort → localPort mappings using the typed ParsePortMap helper.
func portMapToLocalPorts(rule *controlplane.Rule) map[int32]int32 {
	result := make(map[int32]int32)
	for _, pm := range rule.ParsePortMap() {
		result[pm.ContainerPort] = pm.LocalPort
	}
	return result
}
