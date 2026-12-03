package action

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// siblingTunIPs reads session IPs outside the registry lock.
func (svr *Server) siblingTunIPs() []net.IP {
	connections, _ := svr.registry.snapshot()
	var ips []net.IP
	for _, conn := range connections {
		if dp, ok := conn.(handler.DataPlane); ok {
			v4, v6 := dp.GetLocalTunIP()
			if ip := net.ParseIP(v4); ip != nil {
				ips = append(ips, ip)
			}
			if ip := net.ParseIP(v6); ip != nil {
				ips = append(ips, ip)
			}
		}
	}
	return ips
}

// ConnectionList handles the ConnectionList RPC without holding membership locks
// across the peer-daemon health query or session status reads.
func (svr *Server) ConnectionList(ctx context.Context, req *rpc.ConnectionListRequest) (*rpc.ConnectionListResponse, error) {
	connections, currentID := svr.registry.snapshot()
	var ips map[string]tunIP
	if !svr.IsSudo {
		ips = svr.sudoHealthSnapshot(ctx)
	}
	var list []*rpc.Status
	for _, c := range connections {
		list = append(list, svr.buildConnectionStatus(ctx, c, ips))
	}
	return &rpc.ConnectionListResponse{List: list, CurrentConnectionID: currentID}, nil
}

func cleanupConnection(ctx context.Context, conn handler.Connection) error {
	if conn == nil {
		return nil
	}
	var syncCleanupErr error
	if pc, ok := conn.(handler.ProxyController); ok {
		// Temporary Phase B bridge: Phase C replaces this all-session loop with
		// connection-graph deletion. Until then, preserve every failed session and
		// remove metadata only after its own route/clone/worker cleanup succeeds.
		sessions := pc.GetSyncSessions()
		var errs []error
		for _, id := range slices.Sorted(maps.Keys(sessions)) {
			sync := sessions[id]
			if sync == nil {
				pc.RemoveSyncSession(id)
				continue
			}
			if err := sync.Cleanup(ctx); err != nil {
				errs = append(errs, fmt.Errorf("cleanup sync %s (%s): %w", id, strings.Join(sync.Workloads, ","), err))
				continue
			}
			pc.RemoveSyncSession(id)
		}
		syncCleanupErr = errors.Join(errs...)
		if syncCleanupErr != nil {
			plog.G(ctx).Errorf("Failed to clean up sync sessions: %v", syncCleanupErr)
		}
	}
	return errors.Join(syncCleanupErr, conn.Cleanup(ctx))
}

func (svr *Server) ConnectionUse(ctx context.Context, req *rpc.ConnectionUseRequest) (*rpc.ConnectionUseResponse, error) {
	connection, _ := svr.registry.find(req.ConnectionID)
	if err := svr.selectConnection(connection); err != nil {
		return nil, err
	}
	return &rpc.ConnectionUseResponse{}, nil
}

// selectConnection is the sole persistent runtime-selection entry point. The
// exact instance is revalidated after acquiring the gate and checked again when
// published. No adapter or peer-daemon RPC runs under selectionMu.
func (svr *Server) selectConnection(connection handler.Connection) error {
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	return svr.selectConnectionLocked(connection)
}

func (svr *Server) selectConnectionLocked(connection handler.Connection) error {
	if connection == nil {
		return config.ErrConnectionNotFound
	}
	connectionID := connection.GetConnectionID()
	if !svr.registry.containsInstance(connection) {
		return fmt.Errorf("connection %s: %w", connectionID, config.ErrConnectionNotFound)
	}
	if !svr.IsSudo {
		resources, err := svr.lifecycleResources()
		if err != nil {
			return err
		}
		if err = resources.SetCurrentConnection(connectionID); err != nil {
			return err
		}
	}
	if !svr.registry.useInstance(connection) {
		return fmt.Errorf("connection %s: %w", connectionID, config.ErrConnectionNotFound)
	}
	return nil
}

// selectCurrentAfterDelete persists and publishes a deterministic replacement
// only when the deleted connection was selected. CleanupPending connections stay
// retryable, but are not eligible for implicit command selection.
func (svr *Server) selectCurrentAfterDelete(deletedID string) error {
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	return svr.selectCurrentAfterDeleteLocked(deletedID)
}

func (svr *Server) selectCurrentAfterDeleteLocked(deletedID string) error {
	if svr.resources == nil {
		return nil
	}
	snapshot := svr.resources.Snapshot()
	if snapshot.CurrentConnectionID != deletedID {
		return nil
	}
	next := ""
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind == lifecycle.KindConnection && record.Phase == lifecycle.PhaseActive {
			next = key.ID
			break
		}
	}
	if next == "" {
		if err := svr.resources.SetCurrentConnection(""); err != nil {
			return err
		}
		svr.registry.clearCurrent()
		return nil
	}
	connection, _ := svr.registry.find(next)
	return svr.selectConnectionLocked(connection)
}

// restoreCurrentConnection reapplies the persisted selection after connection
// replay without starting or repairing any sync workers.
func (svr *Server) restoreCurrentConnection() error {
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	if svr.resources == nil {
		return nil
	}
	current := svr.resources.Snapshot().CurrentConnectionID
	if current == "" {
		return svr.selectCurrentAfterDeleteLocked("")
	}
	record := svr.resources.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: current}]
	if record == nil || record.Phase != lifecycle.PhaseActive {
		return svr.selectCurrentAfterDeleteLocked(current)
	}
	connection, _ := svr.registry.find(current)
	return svr.selectConnectionLocked(connection)
}
