package action

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// Unsync handles the Unsync RPC, deleting only the selected per-source graphs.
func (svr *Server) Unsync(resp rpc.Daemon_UnsyncServer) error {
	req, err := resp.Recv()
	if err != nil {
		return err
	}
	logger, ctx := svr.initStreamLogger(resp, req.Level, func(msg string) error {
		return resp.Send(&rpc.UnsyncResponse{Message: msg})
	})
	conn := svr.registry.current()
	if conn == nil {
		logger.Infof("No connection found")
		return config.ErrConnectionNotFound
	}
	controller, ok := conn.(handler.ProxyController)
	if !ok {
		return config.ErrConnectionNotFound
	}
	resources, err := svr.lifecycleResources()
	if err != nil {
		return err
	}
	snapshot := resources.Snapshot()
	selected := map[string]struct{}{}
	if len(req.Workloads) == 0 {
		selected, err = selectSyncSessions(snapshot, conn.GetConnectionID(), controller.GetSyncSessions(), nil)
		if err != nil {
			return err
		}
	}
	for _, workload := range req.Workloads {
		matches, selectErr := selectSyncSessions(snapshot, conn.GetConnectionID(), controller.GetSyncSessions(), []string{workload})
		if selectErr != nil {
			return selectErr
		}
		if len(matches) == 0 {
			if control, ok := conn.(*handler.ConnectOptions); ok {
				resolve := svr.resolveSyncSource
				if resolve == nil {
					resolve = resolveSyncSource
				}
				canonical, _, resolveErr := resolve(ctx, control, control.GetWorkloadNamespace(), workload)
				if resolveErr != nil {
					// Preserve the historical unknown-selector no-op. Canonicalization is
					// only a fallback after literal source/clone matching found nothing.
					logger.Debugf("Failed to resolve unsync workload %q: %v", workload, resolveErr)
				} else if canonical != "" {
					matches, selectErr = selectSyncSessions(snapshot, conn.GetConnectionID(), controller.GetSyncSessions(), []string{canonical})
					if selectErr != nil {
						return selectErr
					}
				}
			}
		}
		for id := range matches {
			selected[id] = struct{}{}
		}
	}
	var errs []error
	for _, sessionID := range slices.Sorted(maps.Keys(selected)) {
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
		if err = resources.Delete(ctx, sessionKey); err != nil {
			errs = append(errs, fmt.Errorf("unsync session %s: %w", sessionID, err))
			continue
		}
		controller.RemoveSyncSession(sessionID)
		svr.removeSyncRuntime(sessionID)
	}
	if joined := errors.Join(errs...); joined != nil {
		return errors.Join(config.ErrCleanupFailed, joined)
	}
	return nil
}

func selectSyncSessions(snapshot lifecycle.State, connectionID string, options map[string]*handler.SyncOptions, workloads []string) (map[string]struct{}, error) {
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	type session struct {
		payload lifecyclestore.SyncPayload
		clone   *lifecycle.ResourceRecord
	}
	sessions := map[string]session{}
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind != lifecycle.KindSyncSession || record.Phase == lifecycle.PhaseRemoved || record.Owner == nil || *record.Owner != connectionKey {
			continue
		}
		payload, err := syncPayload(record)
		if err != nil {
			return nil, fmt.Errorf("decode sync session %s: %w", key.ID, err)
		}
		sessions[key.ID] = session{payload: payload, clone: snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: key.ID}]}
	}
	selected := map[string]struct{}{}
	if len(workloads) == 0 {
		for id := range sessions {
			selected[id] = struct{}{}
		}
		return selected, nil
	}
	for _, workload := range workloads {
		var matches []string
		for id, session := range sessions {
			if matchesSyncSession(workload, session.payload, session.clone, options[id]) {
				matches = append(matches, id)
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("workload %s matches multiple sync sessions: %w", workload, lifecycle.ErrResourceConflict)
		}
		if len(matches) == 1 {
			selected[matches[0]] = struct{}{}
		}
	}
	return selected, nil
}

func matchesSyncSession(workload string, payload lifecyclestore.SyncPayload, clone *lifecycle.ResourceRecord, options *handler.SyncOptions) bool {
	if workload == payload.Source || workload == payload.CloneRef.Path || workload == payload.CloneRef.Name {
		return true
	}
	// A legacy multi-source payload repeats all historical sources and targets.
	// Only new per-source payloads may use the original request alias; canonical
	// legacy sources were matched above without consulting the shared list.
	if len(payload.Workloads) == 1 && slices.Contains(payload.Workloads, workload) {
		return true
	}
	if clone != nil && (workload == clone.ObjectRef.Path || workload == clone.ObjectRef.Name) {
		return true
	}
	if options != nil {
		if slices.Contains(options.Workloads, workload) {
			return true
		}
		for source, target := range options.TargetWorkloadNames {
			if workload == source || workload == target {
				return true
			}
		}
	}
	if target := payload.TargetWorkloadNames[payload.Source]; target != "" && workload == target {
		return true
	}
	return false
}
