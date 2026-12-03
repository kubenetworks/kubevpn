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
		list = append(list, buildConnectionStatus(c, ips))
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
	if !svr.registry.use(req.ConnectionID) {
		return nil, config.ErrConnectionNotFound
	}
	return &rpc.ConnectionUseResponse{}, nil
}
