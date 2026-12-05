package action

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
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
	control, ok := conn.(*handler.ConnectOptions)
	if !ok {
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
	selected, err := svr.selectUnsyncSessions(ctx, control, resources.Snapshot(), controller.GetSyncSessions(), req.Workloads)
	if err != nil {
		return err
	}
	var errs []error
	for _, sessionID := range slices.Sorted(maps.Keys(selected)) {
		sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
		deleteErr := func() error {
			unlock := svr.lockSyncAdmission(sessionID)
			defer unlock()
			// Selection is only a hint. Revalidate identity and namespace-aware
			// selectors against fresh Store state before deleting anything.
			snapshot := resources.Snapshot()
			record := snapshot.Resources[sessionKey]
			if record == nil || record.Phase == lifecycle.PhaseRemoved {
				return nil
			}
			current, selectErr := svr.selectUnsyncSessions(ctx, control, snapshot, controller.GetSyncSessions(), req.Workloads)
			if selectErr != nil {
				return selectErr
			}
			if _, ok = current[sessionID]; !ok {
				return nil
			}
			if err = resources.Delete(ctx, sessionKey); err != nil {
				return err
			}
			controller.RemoveSyncSession(sessionID)
			svr.removeSyncRuntime(sessionID)
			return nil
		}()
		if deleteErr != nil {
			errs = append(errs, fmt.Errorf("unsync session %s: %w", sessionID, deleteErr))
		}
	}
	if joined := errors.Join(errs...); joined != nil {
		return errors.Join(config.ErrCleanupFailed, joined)
	}
	return nil
}

func (svr *Server) selectUnsyncSessions(ctx context.Context, control *handler.ConnectOptions, snapshot lifecycle.State, options map[string]*handler.SyncOptions, workloads []string) (map[string]struct{}, error) {
	selected := map[string]struct{}{}
	if len(workloads) == 0 {
		return selectSyncSessions(snapshot, control.GetConnectionID(), options, nil)
	}
	for _, workload := range workloads {
		matches, err := selectSyncSessions(snapshot, control.GetConnectionID(), options, []string{workload})
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			matches, err = svr.resolveUnsyncNamespaceMatches(ctx, control, snapshot, workload)
			if err != nil {
				return nil, err
			}
		}
		for id := range matches {
			selected[id] = struct{}{}
		}
	}
	return selected, nil
}

func (svr *Server) resolveUnsyncNamespaceMatches(ctx context.Context, control *handler.ConnectOptions, snapshot lifecycle.State, workload string) (map[string]struct{}, error) {
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.GetConnectionID()}
	type candidate struct {
		id        string
		payload   lifecyclestore.SyncPayload
		namespace string
	}
	var candidates []candidate
	namespaces := map[string]struct{}{}
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind != lifecycle.KindSyncSession || record.Phase == lifecycle.PhaseRemoved || record.Owner == nil || *record.Owner != connectionKey {
			continue
		}
		payload, err := syncPayload(record)
		if err != nil {
			return nil, fmt.Errorf("decode sync session %s: %w", key.ID, err)
		}
		namespace := payload.WorkloadNamespace
		if namespace == "" {
			namespace = control.GetWorkloadNamespace()
		}
		candidates = append(candidates, candidate{id: key.ID, payload: payload, namespace: namespace})
		namespaces[namespace] = struct{}{}
	}
	matches := map[string]struct{}{}
	for _, namespace := range slices.Sorted(maps.Keys(namespaces)) {
		resolve := svr.resolveSyncSource
		if resolve == nil {
			resolve = resolveSyncSource
		}
		canonical, _, err := resolve(ctx, control, namespace, workload)
		if err != nil {
			// Preserve unknown-selector no-op semantics and let another namespace
			// resolve independently. Already selected deletions are unaffected.
			plog.G(ctx).Debugf("Failed to resolve unsync workload %q in namespace %q: %v", workload, namespace, err)
			continue
		}
		if canonical == "" {
			continue
		}
		for _, candidate := range candidates {
			if candidate.namespace == namespace && candidate.payload.Source == canonical {
				matches[candidate.id] = struct{}{}
			}
		}
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("workload %s matches multiple sync sessions: %w", workload, lifecycle.ErrResourceConflict)
	}
	return matches, nil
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
