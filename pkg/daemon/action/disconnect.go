package action

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/manager"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// Disconnect handles the Disconnect RPC, tearing down VPN tunnel(s).
func (svr *Server) Disconnect(resp rpc.Daemon_DisconnectServer) (err error) {
	req, err := resp.Recv()
	if err != nil {
		return err
	}

	logger := newServerStreamLogger(svr.LogFile, req.Level, func(msg string) error {
		return resp.Send(&rpc.DisconnectResponse{Message: msg})
	})
	ctx := plog.WithLogger(resp.Context(), logger)
	if id := req.GetConnectionID(); id != "" {
		ctx = plog.WithField(ctx, LogFieldConnID, id)
	}

	if svr.IsSudo {
		// The root daemon owns DataSession directly. It must never open or write the
		// user daemon's lifecycle Store. Failed sessions remain available for retry.
		var cleanupErrs []error
		switch {
		case req.GetAll():
			connects, _ := svr.registry.snapshot()
			for _, connect := range connects.Sort() {
				if cleanupErr := cleanupRootConnection(ctx, svr, connect); cleanupErr != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("disconnect %s: %w", connect.GetConnectionID(), cleanupErr))
				}
			}
		case req.GetConnectionID() != "":
			if cleanupErr := disconnect(ctx, svr, req.GetConnectionID()); cleanupErr != nil {
				cleanupErrs = append(cleanupErrs, cleanupErr)
			}
		case req.KubeconfigBytes != nil && req.Namespace != nil:
			connectionID, resolveErr := resolveConnectionIDByKubeconfig(resp.Context(), req.GetSshJump(), req.GetKubeconfigBytes(), req.GetNamespace())
			if resolveErr != nil {
				return resolveErr
			}
			if cleanupErr := disconnect(ctx, svr, connectionID); cleanupErr != nil {
				cleanupErrs = append(cleanupErrs, cleanupErr)
			}
		}
		remaining, _ := svr.registry.snapshot()
		if len(remaining) == 0 {
			_ = dns.CleanupHosts()
		}
		return errors.Join(cleanupErrs...)
	}

	resources, err := svr.lifecycleResources()
	if err != nil {
		return err
	}
	targets, err := svr.disconnectTargets(resp.Context(), req)
	if err != nil {
		return err
	}

	// Emit progress only from the user daemon. RootDataPlane.Delete is the sole
	// root teardown path; its RPC output is consumed by the adapter rather than
	// forwarding a second orchestration stream here.
	plog.StepStart(ctx, "Disconnecting")
	var errs []error
	for _, id := range targets {
		if err = svr.deleteConnectionGraphOrFallback(ctx, resources, id); err != nil {
			errs = append(errs, fmt.Errorf("disconnect %s: %w", id, err))
			continue
		}
		if finishErr := svr.finishConnectionGraphRemoval(id); finishErr != nil {
			errs = append(errs, finishErr)
		}
	}
	if err = errors.Join(errs...); err != nil {
		return errors.Join(config.ErrCleanupFailed, err)
	}

	plog.StepDone(ctx, "Disconnected from the cluster")
	return nil
}

// disconnectTargets resolves all request modes to stable connection IDs. Store
// entries are included so CleanupPending graphs remain retryable even when their
// runtime registry entry is unavailable.
func (svr *Server) disconnectTargets(ctx context.Context, req *rpc.DisconnectRequest) ([]string, error) {
	if !req.GetAll() {
		if id := req.GetConnectionID(); id != "" {
			return []string{id}, nil
		}
		if req.KubeconfigBytes != nil && req.Namespace != nil {
			id, err := resolveConnectionIDByKubeconfig(ctx, req.GetSshJump(), req.GetKubeconfigBytes(), req.GetNamespace())
			if err != nil {
				return nil, err
			}
			return []string{id}, nil
		}
		return nil, nil
	}

	ids := map[string]struct{}{}
	connections, _ := svr.registry.snapshot()
	for _, connection := range connections {
		ids[connection.GetConnectionID()] = struct{}{}
	}
	if svr.resources != nil {
		for key, record := range svr.resources.Snapshot().Resources {
			if key.Kind == lifecycle.KindConnection && record.Phase != lifecycle.PhaseRemoved {
				ids[key.ID] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(ids)), nil
}

func (svr *Server) deleteConnectionGraphOrFallback(ctx context.Context, resources *lifecycle.Manager, connectionID string) error {
	if err := svr.validateConnectionGraphForCleanup(resources, connectionID); err != nil {
		return err
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	snapshot := resources.Snapshot()
	record := snapshot.Resources[key]
	if record != nil && record.Phase != lifecycle.PhaseRemoved {
		return resources.Delete(ctx, key)
	}
	return svr.cleanupConnectionWithoutGraph(ctx, connectionID, &snapshot)
}

// validateConnectionGraphForCleanup fails closed when live runtime ownership is
// not represented by a complete authoritative Store graph. A no-op Manager.Delete
// must never be mistaken for permission to discard live control, root, or sync
// cleanup handles.
func (svr *Server) validateConnectionGraphForCleanup(resources *lifecycle.Manager, connectionID string) error {
	if resources == nil {
		return fmt.Errorf("connection %s lifecycle graph is unavailable", connectionID)
	}
	connection, _ := svr.registry.find(connectionID)
	controller, _ := connection.(handler.ProxyController)
	knownSessions := map[string]struct{}{}
	if controller != nil {
		for sessionID := range controller.GetSyncSessions() {
			knownSessions[sessionID] = struct{}{}
		}
	}
	svr.syncRuntimeMu.Lock()
	for sessionID, runtime := range svr.syncRuntimes {
		if runtime == nil {
			continue
		}
		if runtime.options != nil && runtime.options.ConnectionID == connectionID || runtime.controller != nil && runtime.controller.GetConnectionID() == connectionID {
			knownSessions[sessionID] = struct{}{}
		}
	}
	svr.syncRuntimeMu.Unlock()
	if connection == nil && len(knownSessions) == 0 {
		return nil
	}
	snapshot := resources.Snapshot()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	connectionRecord := snapshot.Resources[connectionKey]
	if connectionRecord == nil || connectionRecord.Phase == lifecycle.PhaseRemoved {
		if len(knownSessions) != 0 {
			return fmt.Errorf("live sync runtime requires non-removed Store record %s", connectionKey.String())
		}
		// Legacy sync-free runtimes use the complete fallback below, which still
		// performs proxy, root, and control cleanup.
		return nil
	}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	dataPlane := snapshot.Resources[dataPlaneKey]
	if connection != nil && dataPlane == nil {
		return fmt.Errorf("live runtime requires Store record %s", dataPlaneKey.String())
	}
	if connection != nil && dataPlane.Phase == lifecycle.PhaseRemoved && connectionRecord.Phase == lifecycle.PhaseActive {
		return fmt.Errorf("active runtime requires non-removed Store record %s", dataPlaneKey.String())
	}
	if dataPlane != nil && dataPlane.Phase == lifecycle.PhaseRemoved {
		for _, record := range snapshot.Resources {
			if record.Phase == lifecycle.PhaseRemoved || record.Owner == nil || *record.Owner != connectionKey {
				continue
			}
			for _, required := range record.Requires {
				if required == dataPlaneKey {
					return fmt.Errorf("pending dependent %s still requires removed Store record %s", record.Key.String(), dataPlaneKey.String())
				}
			}
		}
	}
	for sessionID := range knownSessions {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncRoute, lifecycle.KindSyncClone} {
			key := lifecycle.ResourceKey{Kind: kind, ID: sessionID}
			record := snapshot.Resources[key]
			if record == nil {
				return fmt.Errorf("live sync runtime requires Store record %s", key.String())
			}
			if record.Phase == lifecycle.PhaseRemoved && connectionRecord.Phase == lifecycle.PhaseActive {
				return fmt.Errorf("active sync runtime requires non-removed Store record %s", key.String())
			}
		}
	}
	return nil
}

// finishConnectionGraphRemoval drops runtime references only after the complete
// graph is Removed. Store ownership includes private, never-published runtimes.
// In particular, this function never calls Cleanup a second time.
func (svr *Server) finishConnectionGraphRemoval(connectionID string) error {
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	connection, _ := svr.registry.find(connectionID)
	controller, hasController := connection.(handler.ProxyController)
	snapshot := svr.resources.Snapshot()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	removedSessions := map[string]struct{}{}
	for key, record := range snapshot.Resources {
		if key.Kind == lifecycle.KindSyncSession && record.Phase == lifecycle.PhaseRemoved && record.Owner != nil && *record.Owner == connectionKey {
			removedSessions[key.ID] = struct{}{}
		}
	}
	if hasController {
		for sessionID := range controller.GetSyncSessions() {
			record := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}]
			if record == nil || record.Phase == lifecycle.PhaseRemoved {
				removedSessions[sessionID] = struct{}{}
			}
		}
	}
	for sessionID := range removedSessions {
		if hasController {
			controller.RemoveSyncSession(sessionID)
		}
		svr.removeSyncRuntime(sessionID)
	}
	svr.registry.removeByID(connectionID)
	return svr.selectCurrentAfterDeleteLocked(connectionID)
}

// cleanupConnectionWithoutGraph is the Store-unavailable/missing-record fallback
// for genuinely sync-free runtimes. Any public or graph-owned sync state fails
// closed because connection-only Cleanup cannot delete routes and clones.
func (svr *Server) cleanupConnectionWithoutGraph(ctx context.Context, connectionID string, snapshot *lifecycle.State) error {
	connection, _ := svr.registry.find(connectionID)
	if svr.hasConnectionSyncState(connectionID, connection, snapshot) {
		return errors.Join(config.ErrCleanupFailed, fmt.Errorf("connection %s has sync state and requires lifecycle graph cleanup", connectionID))
	}
	if controller, ok := connection.(handler.ProxyController); ok {
		if err := controller.LeaveAllProxyResources(ctx); err != nil {
			return fmt.Errorf("leave proxy resources before root cleanup: %w", err)
		}
	}
	if svr.GetClient == nil {
		return errors.New("root daemon client is not configured")
	}
	if err := (resourceadapter.RootDataPlane{Client: rootDataPlaneClient{server: svr}}).Delete(ctx, &lifecycle.ResourceRecord{
		Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID},
	}); err != nil {
		return err
	}
	return cleanupConnection(ctx, connection)
}

func (svr *Server) hasConnectionSyncState(connectionID string, connection handler.Connection, snapshot *lifecycle.State) bool {
	if controller, ok := connection.(handler.ProxyController); ok && len(controller.GetSyncSessions()) != 0 {
		return true
	}
	if snapshot != nil {
		for key, record := range snapshot.Resources {
			if key.Kind == lifecycle.KindSyncSession && record.Phase != lifecycle.PhaseRemoved && record.Owner != nil && record.Owner.Kind == lifecycle.KindConnection && record.Owner.ID == connectionID {
				return true
			}
		}
	}
	svr.syncRuntimeMu.Lock()
	defer svr.syncRuntimeMu.Unlock()
	for _, runtime := range svr.syncRuntimes {
		if runtime == nil {
			continue
		}
		if runtime.options != nil && runtime.options.ConnectionID == connectionID {
			return true
		}
		if runtime.controller != nil && runtime.controller.GetConnectionID() == connectionID {
			return true
		}
	}
	return false
}

// finishRuntimeOnlyConnectionRemoval is the sync-free Store-unavailable fallback.
// It uses the same selection gate but cannot perform Store selection updates.
func (svr *Server) finishRuntimeOnlyConnectionRemoval(connectionID string) {
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	svr.registry.removeByID(connectionID)
}

// resolveConnectionIDByKubeconfig derives the stored connection ID for a kubeconfig +
// namespace. Connections are keyed by the ID derived from the *manager* namespace (see
// connect_elevate.go detectAndSetManagerNamespace + GetConnectionID), which may differ
// from the workload namespace, so it is resolved the same way — otherwise the lookup
// misses and the proxy/VPN state leaks when the manager lives in its own namespace.
func resolveConnectionIDByKubeconfig(ctx context.Context, jump *rpc.SshJump, kubeconfigBytes, ns string) (string, error) {
	resolvedBytes, err := resolveKubeconfigBytes(ctx, jump, kubeconfigBytes, false)
	if err != nil {
		return "", err
	}
	return resolveConnectionIDByFactory(ctx, util.InitFactoryByBytes(resolvedBytes, ns), ns)
}

// resolveConnectionIDByFactory derives identity from the request's actual API
// server and manager namespace UID, not from a non-unique namespace string.
func resolveConnectionIDByFactory(ctx context.Context, factory cmdutil.Factory, ns string) (string, error) {
	connect := &handler.ConnectOptions{}
	if err := connect.InitClient(factory); err != nil {
		return "", err
	}
	managerNamespace, err := manager.DetectManagerNamespace(ctx, connect.GetFactory(), ns)
	if err != nil {
		return "", err
	}
	if managerNamespace == "" {
		managerNamespace = ns
	}
	return util.GetConnectionID(ctx, connect.GetClientset().CoreV1().Namespaces(), managerNamespace)
}

// disconnect is the root daemon's direct DataSession cleanup path. User-daemon
// teardown goes through Manager.Delete and RootDataPlane.Delete instead.
func disconnect(ctx context.Context, svr *Server, connectionID string) error {
	connections, _ := svr.registry.snapshot()
	var errs []error
	for _, conn := range connections.Sort() {
		if conn.GetConnectionID() != connectionID {
			continue
		}
		plog.G(ctx).Debugf("Disconnecting connection %q", connectionID)
		if err := cleanupRootConnection(ctx, svr, conn); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func cleanupRootConnection(ctx context.Context, svr *Server, connection handler.Connection) error {
	if err := cleanupConnection(ctx, connection); err != nil {
		return err
	}
	svr.selectionMu.Lock()
	defer svr.selectionMu.Unlock()
	svr.clearPartialDataSession(connection)
	svr.registry.removeInstance(connection)
	svr.registry.resetCurrent(connection.GetConnectionID())
	return nil
}
