package action

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

const currentConfigSchemaVersion = 1

// Config represents the persisted daemon configuration containing secondary connections to restore on startup.
type Config struct {
	SchemaVersion    int                 `json:"SchemaVersion,omitempty"`
	SecondaryConnect []*connectionRecord `json:"SecondaryConnect"`
}

// LoadFromConfig reads persisted connection state from disk and re-establishes previously active connections.
func (svr *Server) LoadFromConfig(ctx context.Context) error {
	content, err := os.ReadFile(config.GetDBPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	jsonConf, err := yaml.YAMLToJSON(content)
	if err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(jsonConf), []byte("null")) {
		return errors.New("persisted configuration is empty")
	}
	var conf Config
	if err = json.Unmarshal(jsonConf, &conf); err != nil {
		return err
	}
	if conf.SchemaVersion < 0 || conf.SchemaVersion > currentConfigSchemaVersion {
		return fmt.Errorf("unsupported persisted schema version %d", conf.SchemaVersion)
	}
	return svr.restoreConnectionRecords(ctx, conf.SecondaryConnect)
}

// restoreConnectionRecords replays validated records through the existing Connect
// stream. It is shared by the legacy compatibility reader and Store v2 recovery.
func (svr *Server) restoreConnectionRecords(ctx context.Context, records []*connectionRecord) error {
	if len(records) == 0 {
		return nil
	}
	type restoreRequest struct {
		index int
		req   *rpc.ConnectRequest
	}
	var restoreErrors []error
	var requests []restoreRequest
	for i, c := range records {
		if c == nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("decode connection %d: empty record", i))
			continue
		}
		if len(c.RequestRaw) == 0 {
			restoreErrors = append(restoreErrors, fmt.Errorf("decode connection %d: missing connect request", i))
			continue
		}
		var req rpc.ConnectRequest
		if err := proto.Unmarshal(c.RequestRaw, &req); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("decode connection %d: %w", i, err))
			continue
		}
		requests = append(requests, restoreRequest{index: i, req: &req})
	}
	if len(requests) == 0 {
		return errors.Join(restoreErrors...)
	}
	var client rpc.DaemonClient
	var err error
	for ctx.Err() == nil {
		_, err = svr.GetClient(true)
		if err != nil {
			if err = waitForDaemonRetry(ctx); err != nil {
				return err
			}
			continue
		}
		client, err = svr.GetClient(false)
		if err != nil {
			if err = waitForDaemonRetry(ctx); err != nil {
				return err
			}
			continue
		}
		break
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	restoreCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(connectionRestoreMetadataKey, "true"))
	for _, request := range requests {
		i := request.index
		req := request.req
		c := records[i]
		var resp rpc.Daemon_ConnectClient
		resp, err = client.Connect(restoreCtx)
		if err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("connect connection %d: %w", i, err))
			continue
		}
		// Restore OwnerID from persisted ConnectOptions so the reconnect
		// reuses the same owner identity, preventing orphaned envoy rules.
		if c.OwnerID != "" {
			req.OwnerID = c.OwnerID
		}
		if err = resp.Send(req); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("send connection %d: %w", i, err))
			continue
		}
		if err = grpcutil.PrintGRPCStream[rpc.ConnectResponse](ctx, resp, svr.LogFile); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("restore connection %d: %w", i, err))
			continue
		}
		if err = svr.restoreSyncMetadata(c); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("restore sync metadata for connection %d: %w", i, err))
		}
	}
	return errors.Join(restoreErrors...)
}

// restoreConnectionsFromStore replays the validated v2 graph directly. Legacy
// files are migration input only and are never needed after the Store is opened.
func (svr *Server) restoreConnectionsFromStore(ctx context.Context, state lifecycle.State) error {
	records := make([]*connectionRecord, 0)
	for _, key := range state.SortedKeys() {
		if key.Kind != lifecycle.KindConnection {
			continue
		}
		record := state.Resources[key]
		if record == nil || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		if len(record.DomainRef.Payload) == 0 {
			return fmt.Errorf("restore connection %s: missing connection payload", key.ID)
		}
		var payload lifecyclestore.ConnectionPayload
		if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
			return fmt.Errorf("restore connection %s: %w", key.ID, err)
		}
		if payload.ConnectionID != "" && payload.ConnectionID != key.ID {
			return fmt.Errorf("restore connection %s: payload identifies %s", key.ID, payload.ConnectionID)
		}
		records = append(records, &connectionRecord{
			RequestRaw: bytes.Clone(payload.RequestRaw), ManagerNamespace: payload.ManagerNamespace,
			WorkloadNamespace: payload.WorkloadNamespace, OriginKubeconfigPath: payload.OriginKubeconfigPath,
			ExtraRouteInfo: routeRecord{ExtraCIDR: slices.Clone(payload.ExtraRouteInfo.ExtraCIDR), ExtraDomain: slices.Clone(payload.ExtraRouteInfo.ExtraDomain), ExtraNodeIP: payload.ExtraRouteInfo.ExtraNodeIP},
			Image:          payload.Image, ImagePullSecretName: payload.ImagePullSecretName, OwnerID: payload.OwnerID, ConnectionID: key.ID,
		})
	}
	return svr.restoreConnectionRecords(ctx, records)
}

// restoreSyncMetadata reattaches persisted sync configuration without starting
// Syncthing, initializing Kubernetes clients, or recovering runtime workers.
func (svr *Server) restoreSyncMetadata(record *connectionRecord) error {
	sessions, err := syncMetadataFromRecord(record)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		return nil
	}
	connection, _ := svr.registry.find(record.ConnectionID)
	control, ok := connection.(*handler.ConnectOptions)
	if !ok {
		return fmt.Errorf("connection %s: %w", record.ConnectionID, config.ErrConnectionNotFound)
	}
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		control.SetSyncSession(id, sessions[id])
	}
	return nil
}

// restoreSyncRuntimes reconstructs deletion ownership from the fully validated
// Schema v2 graph. It deliberately creates no Syncthing workers: recovered clones
// remain Active/Unhealthy until a later phase explicitly restores file syncing.
func (svr *Server) restoreSyncRuntimes(ctx context.Context) error {
	snapshot := svr.resources.Snapshot()
	var errs []error
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind != lifecycle.KindSyncSession || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		payload, err := syncPayload(record)
		if err != nil {
			errs = append(errs, fmt.Errorf("decode sync session %s: %w", key.ID, err))
			continue
		}
		if payload.SessionID == "" {
			payload.SessionID = key.ID
		}
		if payload.SessionID != key.ID {
			errs = append(errs, fmt.Errorf("sync session %s has mismatched payload ID %s", key.ID, payload.SessionID))
			continue
		}
		if payload.Source == "" && len(payload.Workloads) == 1 {
			payload.Source = payload.Workloads[0]
		}
		if payload.Source == "" {
			errs = append(errs, fmt.Errorf("sync session %s has no canonical source", key.ID))
			continue
		}
		func() {
			unlock := svr.lockSyncAdmission(key.ID)
			defer unlock()
			// The pre-lock snapshot is only an enumeration hint. Re-read every
			// record after admission so a completed Unsync cannot be resurrected.
			snapshot = svr.resources.Snapshot()
			record = snapshot.Resources[key]
			if record == nil || record.Phase == lifecycle.PhaseRemoved {
				return
			}
			payload, err = syncPayload(record)
			if err != nil {
				errs = append(errs, fmt.Errorf("decode sync session %s: %w", key.ID, err))
				return
			}
			if payload.SessionID == "" {
				payload.SessionID = key.ID
			}
			if payload.SessionID != key.ID {
				errs = append(errs, fmt.Errorf("sync session %s has mismatched payload ID %s", key.ID, payload.SessionID))
				return
			}
			if payload.Source == "" && len(payload.Workloads) == 1 {
				payload.Source = payload.Workloads[0]
			}
			if payload.Source == "" || record.Owner == nil {
				return
			}
			connection, _ := svr.registry.find(record.Owner.ID)
			control, ok := connection.(*handler.ConnectOptions)
			if !ok {
				errs = append(errs, fmt.Errorf("restore sync session %s: %w", key.ID, config.ErrConnectionNotFound))
				return
			}
			controller, ok := connection.(handler.ProxyController)
			if !ok {
				errs = append(errs, fmt.Errorf("sync session %s owner is not a control session", key.ID))
				return
			}
			if svr.getSyncRuntime(key.ID) != nil {
				return
			}

			// Never mutate metadata already visible through GetSyncSessions. Build a
			// fresh options object and atomically replace it only after reconstruction.
			options := syncOptionsFromPayload(payload)
			options.Workloads = []string{payload.Source}
			options.ConnectionID = record.Owner.ID
			options.SyncSessionID = key.ID
			options.OwnerID = control.GetOwnerID()
			// Legacy payloads repeat the complete historical source→clone map in each
			// per-source record. Rebuild ownership only from this session's graph refs.
			options.TargetWorkloadNames = map[string]string{}
			if options.WorkloadNamespace == "" {
				options.WorkloadNamespace = payload.WorkloadNamespace
			}
			if options.WorkloadNamespace == "" {
				options.WorkloadNamespace = control.GetWorkloadNamespace()
			}
			var request rpc.ConnectRequest
			if err = proto.Unmarshal(control.GetRequestRaw(), &request); err != nil {
				errs = append(errs, fmt.Errorf("decode connection for sync session %s: %w", key.ID, err))
				return
			}
			var kubeconfig []byte
			if control.GetFactory() != nil {
				// The retained Factory carries the live SSH-rewritten endpoint. Raw
				// request bytes predate that rewrite and may be unreachable alone.
				kubeconfig, _, err = util.ConvertToKubeConfigBytes(control.GetFactory())
				if err != nil {
					errs = append(errs, fmt.Errorf("serialize kubeconfig for sync session %s: %w", key.ID, err))
					return
				}
			}
			if len(kubeconfig) == 0 {
				kubeconfig = []byte(request.GetKubeconfigBytes())
			}
			if len(kubeconfig) == 0 {
				errs = append(errs, fmt.Errorf("sync session %s has no kubeconfig for clone cleanup", key.ID))
				return
			}
			sessionCtx, cancel := context.WithCancel(ctx)
			sourceSession := &SessionLifecycle{Ctx: sessionCtx, Cancel: cancel}
			options.SetContext(sourceSession.Ctx)
			options.SetRouteController(controller)
			options.AddRollbackFunc(func() error {
				sourceSession.Teardown()
				return nil
			})
			if err = options.InitClient(util.InitFactoryByBytes(kubeconfig, options.WorkloadNamespace)); err != nil {
				sourceSession.Teardown()
				errs = append(errs, fmt.Errorf("init client for sync session %s: %w", key.ID, err))
				return
			}
			runtime := &syncRuntime{options: options, controller: controller, session: sourceSession, image: request.GetImage()}
			clone := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: key.ID}]
			if clone != nil && clone.Phase != lifecycle.PhaseRemoved {
				adoptSyncClone(runtime, payload.Source, clone)
			}
			if (clone == nil || clone.Phase != lifecycle.PhaseRemoved) && options.TargetWorkloadNames[payload.Source] == "" && !payload.CloneRef.IsZero() {
				adoptSyncClone(runtime, payload.Source, &lifecycle.ResourceRecord{ObjectRef: payload.CloneRef, Phase: lifecycle.PhaseActive})
			}
			control.SetSyncSession(key.ID, options)
			svr.setSyncRuntime(key.ID, runtime)
			if clone == nil && !payload.CloneRef.IsZero() {
				cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: key.ID}
				cloneRef := payload.CloneRef
				if target := options.TargetWorkloadNames[payload.Source]; cloneRef.Path == "" && target != "" {
					cloneRef = syncCloneReference(payload.WorkloadNamespace, target).ObjectRef
					cloneRef.UID = payload.CloneRef.UID
				}
				if err = svr.resourceStore.Update(func(state *lifecycle.State) error {
					if state.Resources[cloneKey] != nil {
						return nil
					}
					owner := key
					state.Resources[cloneKey] = &lifecycle.ResourceRecord{
						Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &owner, Phase: lifecycle.PhaseActive,
						Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.ObserveOnly, ObjectRef: cloneRef,
						DomainRef: lifecycle.DomainRef{Type: record.DomainRef.Type, Version: record.DomainRef.Version, Payload: bytes.Clone(record.DomainRef.Payload)},
					}
					return nil
				}); err != nil {
					errs = append(errs, fmt.Errorf("restore legacy clone record for sync session %s: %w", key.ID, err))
				}
			}
		}()
	}

	connections, _ := svr.registry.snapshot()
	for _, connection := range connections {
		control, ok := connection.(*handler.ConnectOptions)
		if !ok {
			continue
		}
		for id := range control.GetSyncSessions() {
			stored := snapshot.Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: id}]
			if stored == nil || stored.Phase == lifecycle.PhaseRemoved {
				errs = append(errs, fmt.Errorf("sync session %s is absent from the lifecycle store", id))
			}
		}
	}
	return errors.Join(errs...)
}

func syncOptionsFromPayload(payload lifecyclestore.SyncPayload) *handler.SyncOptions {
	options := syncOptionsFromRecord(&syncRecord{
		SessionID: payload.SessionID, WorkloadNamespace: payload.WorkloadNamespace, ManagerNamespace: payload.ManagerNamespace,
		Headers: payload.Headers, Workloads: payload.Workloads,
		ExtraRouteInfo:  routeRecord{ExtraCIDR: payload.ExtraRouteInfo.ExtraCIDR, ExtraDomain: payload.ExtraRouteInfo.ExtraDomain, ExtraNodeIP: payload.ExtraRouteInfo.ExtraNodeIP},
		TargetContainer: payload.TargetContainer, TargetImage: payload.TargetImage, TargetWorkloadNames: payload.TargetWorkloadNames,
		OriginKubeconfigPath: payload.OriginKubeconfigPath, LocalDir: payload.LocalDir, RemoteDir: payload.RemoteDir,
	})
	options.RequestWorkloads = syncDisplayIdentity(payload.Source, payload.Workloads)
	if payload.Source != "" {
		options.Workloads = []string{payload.Source}
	}
	return options
}

// recoverSyncResources observes active graphs without recreating workers, then
// retries each pending graph from its session root to preserve route→clone→worker order.
func (svr *Server) recoverSyncResources(ctx context.Context) error {
	resources := svr.resources
	snapshot := resources.Snapshot()
	var errs []error
	for _, key := range snapshot.SortedKeys() {
		record := resources.Snapshot().Resources[key]
		if key.Kind != lifecycle.KindSyncSession || record == nil || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		if record.Phase != lifecycle.PhaseActive {
			if err := resources.Delete(ctx, key); err != nil {
				errs = append(errs, fmt.Errorf("recover sync session %s: %w", key.ID, err))
				continue
			}
			if record.Owner != nil {
				if connection, _ := svr.registry.find(record.Owner.ID); connection != nil {
					if controller, ok := connection.(handler.ProxyController); ok {
						controller.RemoveSyncSession(key.ID)
					}
				}
			}
			svr.removeSyncRuntime(key.ID)
			continue
		}

		var observationErrs []error
		observations := map[lifecycle.ResourceKey]lifecycle.Observation{}
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			childKey := lifecycle.ResourceKey{Kind: kind, ID: key.ID}
			child := resources.Snapshot().Resources[childKey]
			if child == nil || child.Phase == lifecycle.PhaseRemoved {
				continue
			}
			observation, err := resources.Observe(withSyncRecoveryObservation(ctx), childKey)
			observations[childKey] = observation
			if err != nil {
				observationErrs = append(observationErrs, fmt.Errorf("observe %s: %w", childKey.String(), err))
			}
		}
		observationErr := errors.Join(observationErrs...)
		if observationErr != nil {
			plog.G(ctx).Warnf("Sync session %s remains active but unhealthy after restart: %v", key.ID, observationErr)
		}
		if err := svr.resourceStore.Update(func(state *lifecycle.State) error {
			session := state.Resources[key]
			if session == nil || session.Phase != lifecycle.PhaseActive {
				return nil
			}
			session.Health = lifecycle.HealthUnhealthy
			session.LastError = errorString(observationErr)
			session.Revision++
			for childKey, observation := range observations {
				child := state.Resources[childKey]
				if child == nil || child.Phase != lifecycle.PhaseActive {
					continue
				}
				if !observation.ObjectRef.IsZero() {
					child.ObjectRef = observation.ObjectRef
				}
				child.Health = lifecycle.HealthUnhealthy
				child.Revision++
			}
			return nil
		}); err != nil {
			errs = append(errs, fmt.Errorf("persist recovered sync session %s: %w", key.ID, err))
		}
	}
	return errors.Join(errs...)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// RestoreAndReconcile rebuilds the authoritative user registry before reaping
// orphaned root sessions. Incomplete restores must never trigger destructive cleanup.
func (svr *Server) RestoreAndReconcile(ctx context.Context) {
	if svr.IsSudo {
		return
	}
	// Hold the persistence lock across the whole batch, not just the final
	// write. External Connect/Disconnect persistence must not publish a partial
	// registry while records are still being replayed.
	svr.persistMu.Lock()
	resources, loadErr := svr.lifecycleResources()
	var recoverErr error
	if loadErr == nil {
		loadErr = svr.restoreConnectionsFromStore(ctx, resources.Snapshot())
	}
	if loadErr == nil {
		loadErr = svr.restoreCurrentConnection()
	}
	if loadErr == nil {
		loadErr = svr.recoverRouteResources(ctx)
	}
	if loadErr == nil {
		loadErr = svr.restoreSyncRuntimes(ctx)
	}
	if loadErr == nil {
		recoverErr = svr.recoverSyncResources(ctx)
	}
	svr.persistMu.Unlock()
	if loadErr != nil {
		plog.G(ctx).Errorf("Failed to restore persisted resources; skipping recovery and root reconciliation: %v", loadErr)
		return
	}
	if recoverErr != nil {
		plog.G(ctx).Errorf("Failed to converge recovered sync resources: %v", recoverErr)
	}
	if err := sweepTempKubeconfigFiles(ctx, resources, time.Now(), false); err != nil {
		plog.G(ctx).Errorf("Failed to sweep stale temporary kubeconfigs: %v", err)
	}
	svr.ReconcileSudoConnections(ctx)
}

func waitForDaemonRetry(ctx context.Context) error {
	timer := time.NewTimer(config.DaemonPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ReconcileSudoConnections reaps orphaned sudo (data-plane) DataSessions left after daemon
// drift — e.g. the user daemon was restarted (or lost its persisted state) while the sudo
// daemon kept running with connections the user daemon no longer tracks. Such an orphan holds
// a phantom TUN, and (its cluster being unreachable) previously wedged commands via the
// status read path. Call once at startup, AFTER LoadFromConfig has re-established the
// authoritative set.
//
// User daemon only. To avoid racing an in-flight connect — forwardConnectToSudo registers the
// sudo DataSession BEFORE appending to the user slice — it reaps only sudo connections that
// are BOTH absent from the user daemon's set AND not reporting "connected": an establishing or
// healthy connection reports connected and is spared, while an orphan (unreachable cluster →
// dead heartbeat) reports unhealthy/disconnected. Best-effort.
func (svr *Server) ReconcileSudoConnections(ctx context.Context) {
	if svr.IsSudo || svr.GetClient == nil {
		return
	}
	cli, err := svr.GetClient(true)
	if err != nil {
		return
	}
	statusCtx, cancel := context.WithTimeout(ctx, config.SudoStatusTimeout)
	resp, err := cli.Status(statusCtx, &rpc.StatusRequest{})
	cancel()
	if err != nil {
		return
	}

	connections, _ := svr.registry.snapshot()
	userIDs := make(map[string]struct{}, len(connections))
	for _, c := range connections {
		userIDs[c.GetConnectionID()] = struct{}{}
	}

	for _, s := range resp.GetList() {
		id := s.GetConnectionID()
		if id == "" {
			continue
		}
		if _, ok := userIDs[id]; ok {
			continue // tracked by the user daemon — not an orphan
		}
		if s.GetStatus() == StatusOk {
			continue // establishing or healthy — spare it (avoid racing an in-flight connect)
		}
		plog.G(ctx).Infof("Reaping orphaned data-plane connection %s (status=%s) with no user-daemon owner", id, s.GetStatus())
		if err := svr.reapSudoConnection(ctx, cli, id); err != nil {
			plog.G(ctx).Warnf("Failed to reap orphaned connection %s: %v", id, err)
		}
	}
}

// reapSudoConnection asks the sudo daemon to disconnect a single orphaned connection by ID.
// The sudo daemon's Disconnect handler (IsSudo) removes the connection and tears down its
// data plane directly — no leave/forward orchestration, which is correct for an orphan whose
// cluster is unreachable.
func (svr *Server) reapSudoConnection(ctx context.Context, cli rpc.DaemonClient, id string) error {
	stream, err := cli.Disconnect(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&rpc.DisconnectRequest{ConnectionID: ptr.To(id)}); err != nil {
		return err
	}
	return grpcutil.PrintGRPCStream[rpc.DisconnectResponse](ctx, stream, svr.LogFile)
}

// CleanupConfig removes the user daemon's persisted configuration file from disk.
func (svr *Server) CleanupConfig() error {
	if svr.IsSudo {
		return nil
	}
	svr.persistMu.Lock()
	defer svr.persistMu.Unlock()
	return os.Remove(config.GetDBPath())
}

var renameFile = os.Rename

// writeFileAtomically replaces path only after a complete private temporary file
// has been written and synced in the same directory.
func writeFileAtomically(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tempPath := f.Name()
	defer func() {
		_ = f.Close()
		if err != nil {
			_ = os.Remove(tempPath)
		}
	}()
	if err = f.Chmod(mode); err != nil {
		return fmt.Errorf("set temporary file permissions: %w", err)
	}
	if _, err = f.Write(data); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err = renameFile(tempPath, path); err != nil {
		// On Windows a concurrent reader holding the previous file keeps it delete-pending,
		// briefly denying its replacement; retry while the error stays transient.
		for i := 0; i < 50 && isTransientReplaceError(err); i++ {
			time.Sleep(20 * time.Millisecond)
			if err = renameFile(tempPath, path); err == nil {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("replace persisted configuration: %w", err)
		}
	}
	if err = syncDirectory(dir); err != nil {
		return fmt.Errorf("sync configuration directory: %w", err)
	}
	return nil
}

type tunIP struct {
	v4, v6 string
	// status is the data-plane verdict computed by the sudo daemon (it owns the TUN and
	// observes heartbeat replies). The user daemon reuses it instead of recomputing.
	status string
}

// probeSudo queries the sudo daemon's Status (bounded by config.SudoStatusTimeout) and returns
// the per-connection data-plane state (TUN IPs + computed status) it owns, together with any
// error. The error is surfaced — not swallowed — so callers can distinguish a genuinely-down
// daemon (config.ErrDaemonNotRunning: socket missing / health gate failed) from a transient
// RPC failure (e.g. the sudo daemon restarting). On a connection-level error (codes.Unavailable)
// the stale cached client is dropped so the next probe redials and re-runs the health gate.
func (svr *Server) probeSudo(ctx context.Context) (map[string]tunIP, error) {
	if svr.GetClient == nil {
		return nil, nil
	}
	cli, err := svr.GetClient(true)
	if err != nil {
		return nil, err
	}
	// Bound the cross-daemon hop so a wedged sudo daemon can never stall an otherwise-local
	// user-daemon command (defense in depth beyond the cache-only read path). On timeout the
	// user daemon reports without the sudo-owned TUN IPs rather than blocking.
	ctx, cancel := context.WithTimeout(ctx, config.SudoStatusTimeout)
	defer cancel()
	resp, err := cli.Status(ctx, &rpc.StatusRequest{})
	if err != nil {
		if svr.InvalidateClient != nil && status.Code(err) == codes.Unavailable {
			svr.InvalidateClient(true)
		}
		return nil, err
	}
	m := make(map[string]tunIP, len(resp.GetList()))
	for _, s := range resp.GetList() {
		m[s.GetConnectionID()] = tunIP{
			v4:     s.GetIPv4(),
			v6:     s.GetIPv6(),
			status: s.GetStatus(),
		}
	}
	return m, nil
}

// getSudoTunIPs is the map-only convenience wrapper over probeSudo used by on-demand status
// reads. Unlike the old implementation it logs (rather than silently swallows) probe failures,
// returning nil so callers fall back to their local view.
func (svr *Server) getSudoTunIPs(ctx context.Context) map[string]tunIP {
	m, err := svr.probeSudo(ctx)
	if err != nil {
		plog.G(ctx).Warnf("Probe sudo daemon status failed: %v", err)
	}
	return m
}

// sudoProcessAlive is the crash-safe PID pre-check used by the liveness monitor. It is a var so
// tests can stub the process check without a real root-daemon PID file.
var sudoProcessAlive = sudoProcessAliveImpl

// MonitorSudoLiveness periodically probes the root (sudo) daemon and caches a per-connection
// health snapshot the user daemon serves from Status/ConnectionList. It is the peer-liveness
// edge the dual-daemon design otherwise lacked: after Connect returns there is no long-lived
// stream between the two daemons, so without this a crashed root daemon is only noticed lazily
// on the next CLI call. It REPORTS only — recovery (respawning the root daemon) needs
// interactive privilege escalation and is deferred to the next CLI command's StartupDaemon.
// User daemon only.
func (svr *Server) MonitorSudoLiveness(ctx context.Context) {
	if svr.IsSudo {
		return
	}
	svr.healthMu.Lock()
	svr.sudoHealthy = true // start optimistic so only genuine transitions are logged
	svr.healthMu.Unlock()

	ticker := time.NewTicker(config.SudoLivenessProbeInterval)
	defer ticker.Stop()
	for {
		svr.refreshSudoHealth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshSudoHealth performs one liveness probe and updates the cached snapshot.
func (svr *Server) refreshSudoHealth(ctx context.Context) {
	// Cheap crash-safe pre-check: a dead root-daemon process means the data plane is gone, so
	// report disconnected without a doomed gRPC dial (works for kill -9, unlike a stale socket).
	if !sudoProcessAlive() {
		svr.storeSudoHealth(ctx, map[string]tunIP{}, false, "root daemon process not running")
		return
	}
	m, err := svr.probeSudo(ctx)
	if err == nil {
		svr.storeSudoHealth(ctx, m, true, "")
		return
	}
	if errors.Is(err, config.ErrDaemonNotRunning) {
		svr.storeSudoHealth(ctx, map[string]tunIP{}, false, err.Error())
		return
	}
	// Transient failure (daemon alive but not answering, e.g. mid-restart): keep the last-known
	// connections but downgrade them to unhealthy rather than flapping straight to disconnected.
	svr.degradeSudoHealth(ctx, err)
}

// storeSudoHealth replaces the cached snapshot, logging only on a reachability transition to
// avoid a log line every probe interval.
func (svr *Server) storeSudoHealth(ctx context.Context, m map[string]tunIP, healthy bool, reason string) {
	svr.healthMu.Lock()
	was := svr.sudoHealthy
	svr.sudoHealth = m
	svr.sudoHealthy = healthy
	svr.healthMu.Unlock()
	switch {
	case was && !healthy:
		plog.G(ctx).Warnf("Root daemon liveness lost (%s); connections reported unhealthy/disconnected until it is restarted by the next CLI command", reason)
	case !was && healthy:
		plog.G(ctx).Infof("Root daemon liveness restored")
	}
}

// degradeSudoHealth downgrades every cached connection to unhealthy on a transient probe error.
func (svr *Server) degradeSudoHealth(ctx context.Context, cause error) {
	svr.healthMu.RLock()
	degraded := make(map[string]tunIP, len(svr.sudoHealth))
	for id, s := range svr.sudoHealth {
		s.status = StatusUnhealthy
		degraded[id] = s
	}
	svr.healthMu.RUnlock()
	svr.storeSudoHealth(ctx, degraded, false, "transient probe failure: "+cause.Error())
}

// sudoHealthSnapshot returns the cached per-connection sudo data-plane state for the user
// daemon's status reads. It falls back to a live probe only while the cache is still cold
// (before MonitorSudoLiveness has produced its first snapshot).
func (svr *Server) sudoHealthSnapshot(ctx context.Context) map[string]tunIP {
	svr.healthMu.RLock()
	cached := svr.sudoHealth
	svr.healthMu.RUnlock()
	if cached == nil {
		return svr.getSudoTunIPs(ctx)
	}
	cp := make(map[string]tunIP, len(cached))
	for k, v := range cached {
		cp[k] = v
	}
	return cp
}
