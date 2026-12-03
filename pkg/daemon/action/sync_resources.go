package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	clusterworkload "github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// syncRuntime retains the live objects needed by adapters, including a partial
// creation that is intentionally absent from the public active-session collection.
type syncRuntime struct {
	options    *handler.SyncOptions
	controller handler.ProxyController
	session    *SessionLifecycle
	parent     *SessionLifecycle
	image      string
	cloneReady bool
}

func (svr *Server) lifecycleResources() (*lifecycle.Manager, error) {
	svr.resourcesMu.Lock()
	defer svr.resourcesMu.Unlock()
	if svr.resources != nil {
		return svr.resources, nil
	}
	store, err := lifecyclestore.OpenWithMigration(config.GetLifecycleStorePath(), config.GetDBPath())
	if err != nil {
		return nil, err
	}
	hooks := resourceadapter.SyncHooks{
		EnsureClone: svr.ensureSyncClone,
		EnsureRoute: svr.ensureSyncRoute,
		DeleteRoute: svr.deleteSyncRoute,
		DeleteClone: svr.deleteSyncClone,
		StopWorkers: svr.stopSyncWorkers,
		Observe: func(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			// Runtime/Kubernetes recovery is deliberately left to the recovery task.
			return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
		},
	}
	svr.resourceStore = store
	svr.resources = lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindSyncSession: resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:   resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:   resourceadapter.SyncRouteAdapter{Hooks: hooks},
	})
	return svr.resources, nil
}

func (svr *Server) syncWorkloads(session *SessionLifecycle, req *rpc.SyncRequest, connectionID string) error {
	created := map[string]struct{}{}
	defer func() {
		for sessionID := range created {
			if svr.getSyncRuntime(sessionID) != nil {
				return
			}
		}
		session.Teardown()
	}()
	resources, err := svr.lifecycleResources()
	if err != nil {
		return err
	}
	connection, _ := svr.registry.find(connectionID)
	control, ok := connection.(*handler.ConnectOptions)
	if !ok {
		return fmt.Errorf("cluster %s not found: %w", connectionID, config.ErrConnectionNotFound)
	}
	controller, ok := connection.(handler.ProxyController)
	if !ok {
		return fmt.Errorf("cluster %s is not a control session: %w", connectionID, config.ErrConnectionNotFound)
	}
	if err = svr.ensureSyncParents(control); err != nil {
		return err
	}
	kubeconfigBytes, err := resolveKubeconfigBytes(session.Ctx, req.SshJump, req.KubeconfigBytes, false)
	if err != nil {
		plog.G(session.Ctx).Errorf("Failed to resolve kubeconfig: %v", err)
		return err
	}

	var errs []error
	for _, workload := range req.Workloads {
		if err = svr.syncWorkload(session, resources, control, controller, req, kubeconfigBytes, workload, created); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (svr *Server) syncWorkload(parent *SessionLifecycle, resources *lifecycle.Manager, control *handler.ConnectOptions, controller handler.ProxyController, req *rpc.SyncRequest, kubeconfigBytes []byte, workload string, created map[string]struct{}) error {
	resolve := svr.resolveSyncSource
	if resolve == nil {
		resolve = resolveSyncSource
	}
	canonical, uid, err := resolve(parent.Ctx, control, workload)
	if err != nil {
		return fmt.Errorf("resolve sync source %s: %w", workload, err)
	}
	if uid == "" {
		return fmt.Errorf("resolve uid for %s: %w", workload, lifecycle.ErrResourceConflict)
	}
	connectionID := control.GetConnectionID()
	sessionID := lifecycle.StableID(connectionID, canonical)
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	operationID := uuid.NewString()
	existing := resources.Snapshot().Resources[sessionKey]
	if existing != nil && existing.Phase != lifecycle.PhaseRemoved {
		var previous lifecyclestore.SyncPayload
		if err = json.Unmarshal(existing.DomainRef.Payload, &previous); err != nil {
			return fmt.Errorf("decode existing sync %s: %w", canonical, err)
		}
		if previous.SourceUID != uid {
			return fmt.Errorf("sync source %s changed UID: %w", canonical, lifecycle.ErrResourceConflict)
		}
		if existing.Phase == lifecycle.PhaseActive && existing.OperationID != operationID {
			return fmt.Errorf("sync source %s: %w", canonical, lifecycle.ErrAlreadyExists)
		}
		if existing.Phase != lifecycle.PhaseActive && existing.OperationID != "" {
			operationID = existing.OperationID
		}
	} else {
		for _, options := range control.GetSyncSessions() {
			if options != nil && slices.Contains(options.Workloads, canonical) {
				return fmt.Errorf("sync source %s: %w", canonical, lifecycle.ErrAlreadyExists)
			}
		}
	}

	options := newSyncOptions(req, canonical)
	sessionCtx, cancel := context.WithCancel(parent.Ctx)
	sourceSession := &SessionLifecycle{Ctx: sessionCtx, Cancel: cancel}
	options.SetContext(sourceSession.Ctx)
	options.SetRouteController(controller)
	options.AddRollbackFunc(func() error {
		sourceSession.Teardown()
		return nil
	})
	if err = options.InitClient(util.InitFactoryByBytes(kubeconfigBytes, req.Namespace)); err != nil {
		sourceSession.Teardown()
		return fmt.Errorf("init sync client for %s: %w", canonical, err)
	}
	runtime := &syncRuntime{options: options, controller: controller, session: sourceSession, parent: parent, image: req.Image}
	svr.setSyncRuntime(sessionID, runtime)
	created[sessionID] = struct{}{}

	extraRoute := handler.ParseExtraRouteFromRPC(req.ExtraRoute)
	payload := lifecyclestore.SyncPayload{
		WorkloadNamespace: req.Namespace, ManagerNamespace: control.GetManagerNamespace(),
		Headers: maps.Clone(req.Headers), Workloads: []string{workload},
		ExtraRouteInfo:  lifecyclestore.RoutePayload{ExtraCIDR: slices.Clone(extraRoute.ExtraCIDR), ExtraDomain: slices.Clone(extraRoute.ExtraDomain), ExtraNodeIP: extraRoute.ExtraNodeIP},
		TargetContainer: req.TargetContainer, TargetImage: req.TargetImage, TargetWorkloadNames: map[string]string{},
		OriginKubeconfigPath: req.OriginKubeconfigPath, LocalDir: req.LocalDir, RemoteDir: req.RemoteDir,
		Source: canonical, SourceUID: uid, SessionID: sessionID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		svr.removeSyncRuntime(sessionID)
		sourceSession.Teardown()
		return fmt.Errorf("encode sync %s: %w", canonical, err)
	}
	domain := lifecycle.DomainRef{Type: "sync", Version: 1, Payload: raw}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: control.GetManagerNamespace() + "/" + config.ConfigMapPodTrafficManager}
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
	records := []lifecycle.ResourceRecord{
		{Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
		{Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
		{Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey}, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
	}
	if err = resources.EnsureGraph(parent.Ctx, records); err != nil {
		if resources.Snapshot().Resources[sessionKey] == nil {
			svr.removeSyncRuntime(sessionID)
			sourceSession.Teardown()
		}
		return fmt.Errorf("sync %s: %w", canonical, err)
	}
	clone := resources.Snapshot().Resources[cloneKey]
	if clone == nil || clone.ObjectRef.Path == "" {
		return fmt.Errorf("sync clone for workload %s not found", canonical)
	}
	options.TargetWorkloadNames = map[string]string{canonical: clone.ObjectRef.Path}
	if control.GetSyncSessions()[sessionID] == nil {
		controller.SetSyncSession(sessionID, options)
	}
	return nil
}

func newSyncOptions(req *rpc.SyncRequest, canonical string) *handler.SyncOptions {
	return &handler.SyncOptions{
		WorkloadNamespace: req.Namespace, Headers: maps.Clone(req.Headers), Workloads: []string{canonical},
		ExtraRouteInfo: *handler.ParseExtraRouteFromRPC(req.ExtraRoute), OriginKubeconfigPath: req.OriginKubeconfigPath,
		TargetContainer: req.TargetContainer, TargetImage: req.TargetImage, TargetWorkloadNames: map[string]string{},
		LocalDir: req.LocalDir, RemoteDir: req.RemoteDir,
	}
}

func resolveSyncSource(ctx context.Context, control *handler.ConnectOptions, workload string) (string, string, error) {
	_, controller, err := clusterworkload.GetTopOwnerObject(ctx, control.GetFactory(), control.GetWorkloadNamespace(), workload)
	if err != nil {
		return "", "", err
	}
	object, ok := controller.Object.(*unstructured.Unstructured)
	if !ok {
		return "", "", fmt.Errorf("resolve source %s: unexpected object type %T", workload, controller.Object)
	}
	canonical := fmt.Sprintf("%s/%s", controller.Mapping.Resource.GroupResource().String(), controller.Name)
	return canonical, string(object.GetUID()), nil
}

func (svr *Server) ensureSyncParents(control *handler.ConnectOptions) error {
	connectionID := control.GetConnectionID()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	managerNamespace := control.GetManagerNamespace()
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: managerNamespace + "/" + config.ConfigMapPodTrafficManager}
	if svr.resourceStore == nil {
		snapshot := svr.resources.Snapshot()
		for _, key := range []lifecycle.ResourceKey{connectionKey, dataPlaneKey, managerKey} {
			if snapshot.Resources[key] == nil {
				return fmt.Errorf("required resource %s not found: %w", key.String(), config.ErrConnectionNotFound)
			}
		}
		return nil
	}
	extraRoute := control.ExtraRouteInfo
	connectionPayload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: control.GetRequestRaw(), ManagerNamespace: managerNamespace, WorkloadNamespace: control.GetWorkloadNamespace(),
		ExtraRouteInfo:       lifecyclestore.RoutePayload{ExtraCIDR: slices.Clone(extraRoute.ExtraCIDR), ExtraDomain: slices.Clone(extraRoute.ExtraDomain), ExtraNodeIP: extraRoute.ExtraNodeIP},
		OriginKubeconfigPath: control.GetOriginKubeconfigPath(), Image: control.Image, ImagePullSecretName: control.ImagePullSecretName,
		OwnerID: control.GetOwnerID(), ConnectionID: connectionID,
	})
	if err != nil {
		return err
	}
	return svr.resourceStore.Update(func(state *lifecycle.State) error {
		if connection := state.Resources[connectionKey]; connection != nil && (connection.Phase == lifecycle.PhaseDeleting || connection.Phase == lifecycle.PhaseCleanupPending) {
			return fmt.Errorf("connection %s: %w", connectionID, lifecycle.ErrParentDeleting)
		}
		if state.Resources[managerKey] == nil {
			state.Resources[managerKey] = &lifecycle.ResourceRecord{
				Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
				ObjectRef: lifecycle.ObjectRef{Namespace: managerNamespace, Name: config.ConfigMapPodTrafficManager},
			}
		}
		if state.Resources[connectionKey] == nil {
			state.Resources[connectionKey] = &lifecycle.ResourceRecord{
				Key: connectionKey, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey}, Phase: lifecycle.PhaseActive,
				Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
				DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: connectionPayload},
			}
		}
		if state.Resources[dataPlaneKey] == nil {
			state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{
				Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive,
				Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
			}
		}
		return nil
	})
}

func (svr *Server) setSyncRuntime(sessionID string, runtime *syncRuntime) {
	svr.syncRuntimeMu.Lock()
	defer svr.syncRuntimeMu.Unlock()
	if svr.syncRuntimes == nil {
		svr.syncRuntimes = map[string]*syncRuntime{}
	}
	svr.syncRuntimes[sessionID] = runtime
}

func (svr *Server) getSyncRuntime(sessionID string) *syncRuntime {
	svr.syncRuntimeMu.Lock()
	defer svr.syncRuntimeMu.Unlock()
	return svr.syncRuntimes[sessionID]
}

func (svr *Server) removeSyncRuntime(sessionID string) {
	svr.syncRuntimeMu.Lock()
	removed := svr.syncRuntimes[sessionID]
	delete(svr.syncRuntimes, sessionID)
	parentInUse := false
	if removed != nil && removed.parent != nil {
		for _, runtime := range svr.syncRuntimes {
			if runtime != nil && runtime.parent == removed.parent {
				parentInUse = true
				break
			}
		}
	}
	svr.syncRuntimeMu.Unlock()
	if removed != nil && removed.parent != nil && !parentInUse {
		removed.parent.Teardown()
	}
}

func syncPayload(record *lifecycle.ResourceRecord) (lifecyclestore.SyncPayload, error) {
	var payload lifecyclestore.SyncPayload
	err := json.Unmarshal(record.DomainRef.Payload, &payload)
	return payload, err
}

func (svr *Server) ensureSyncClone(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	payload, err := syncPayload(record)
	if err != nil {
		return lifecycle.Observation{}, err
	}
	runtime := svr.getSyncRuntime(payload.SessionID)
	if runtime == nil {
		return lifecycle.Observation{}, fmt.Errorf("sync runtime %s not found", payload.SessionID)
	}
	target := runtime.options.TargetWorkloadNames[payload.Source]
	if target != "" {
		observation := syncCloneReference(payload.WorkloadNamespace, target)
		observation.Health = lifecycle.HealthHealthy
		if runtime.cloneReady {
			return observation, nil
		}
		return observation, errors.New("previous sync clone creation is incomplete")
	}
	err = runtime.options.DoSync(ctx, runtime.image)
	target = runtime.options.TargetWorkloadNames[payload.Source]
	if target == "" {
		return lifecycle.Observation{}, err
	}
	observation := syncCloneReference(payload.WorkloadNamespace, target)
	if err != nil {
		return observation, err
	}
	info, err := clusterworkload.GetUnstructuredObject(runtime.options.GetFactory(), payload.WorkloadNamespace, target)
	if err != nil {
		return observation, err
	}
	if object, ok := info.Object.(*unstructured.Unstructured); ok {
		observation.ObjectRef.Name = info.Name
		observation.ObjectRef.UID = string(object.GetUID())
	}
	observation.Health = lifecycle.HealthHealthy
	runtime.cloneReady = true
	return observation, nil
}

func syncCloneReference(namespace, target string) lifecycle.Observation {
	name := target
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		name = name[slash+1:]
	}
	return lifecycle.Observation{ObjectRef: lifecycle.ObjectRef{Namespace: namespace, Name: name, Path: target}}
}

func (svr *Server) ensureSyncRoute(ctx context.Context, record *lifecycle.ResourceRecord) error {
	payload, err := syncPayload(record)
	if err != nil {
		return err
	}
	runtime := svr.getSyncRuntime(payload.SessionID)
	if runtime == nil {
		return fmt.Errorf("sync runtime %s not found", payload.SessionID)
	}
	target := runtime.options.TargetWorkloadNames[payload.Source]
	if target == "" {
		return fmt.Errorf("sync clone for workload %s not found", payload.Source)
	}
	if err = runtime.controller.CreateRemoteSyncRoutes(ctx, payload.WorkloadNamespace, payload.Headers, []handler.SyncRoute{{Workload: payload.Source, TargetWorkload: target}}, runtime.image); err != nil {
		return err
	}
	if err = runtime.controller.RefreshConfigMapCache(ctx); err != nil {
		plog.G(ctx).Debugf("Failed to refresh ConfigMap cache after sync: %v", err)
	}
	return nil
}

func (svr *Server) deleteSyncRoute(ctx context.Context, record *lifecycle.ResourceRecord) error {
	payload, options, controller, err := svr.syncOptionsForRecord(record)
	if err != nil {
		return err
	}
	if options != nil {
		options.SetRouteController(controller)
		return ignoreSyncNotFound(options.DeleteRoutes(ctx))
	}
	if controller == nil {
		return fmt.Errorf("sync route controller for %s not found", payload.SessionID)
	}
	return ignoreSyncNotFound(controller.LeaveResource(ctx, []handler.Resources{{Namespace: payload.WorkloadNamespace, Workload: payload.Source}}, controller.GetOwnerID()))
}

func (svr *Server) deleteSyncClone(ctx context.Context, record *lifecycle.ResourceRecord) error {
	_, options, _, err := svr.syncOptionsForRecord(record)
	if err != nil {
		return err
	}
	if options == nil {
		if record.ObjectRef.IsZero() {
			return nil
		}
		return fmt.Errorf("sync runtime for clone %s not found", record.ObjectRef.Path)
	}
	return ignoreSyncNotFound(options.DeleteClones(ctx))
}

func (svr *Server) stopSyncWorkers(ctx context.Context, record *lifecycle.ResourceRecord) error {
	payload, options, _, err := svr.syncOptionsForRecord(record)
	if err != nil {
		return err
	}
	if options != nil {
		options.StopWorkers()
	}
	if runtime := svr.getSyncRuntime(payload.SessionID); runtime != nil {
		runtime.session.Teardown()
	}
	return nil
}

func (svr *Server) syncOptionsForRecord(record *lifecycle.ResourceRecord) (lifecyclestore.SyncPayload, *handler.SyncOptions, handler.ProxyController, error) {
	payload, err := syncPayload(record)
	if err != nil {
		return payload, nil, nil, err
	}
	runtime := svr.getSyncRuntime(payload.SessionID)
	if runtime != nil {
		return payload, runtime.options, runtime.controller, nil
	}
	session := svr.resources.Snapshot().Resources[lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: payload.SessionID}]
	if session == nil || session.Owner == nil {
		return payload, nil, nil, fmt.Errorf("sync session %s has no connection owner", payload.SessionID)
	}
	connection, _ := svr.registry.find(session.Owner.ID)
	controller, ok := connection.(handler.ProxyController)
	if !ok {
		return payload, nil, nil, fmt.Errorf("sync connection %s not found: %w", session.Owner.ID, config.ErrConnectionNotFound)
	}
	options := controller.GetSyncSessions()[payload.SessionID]
	if options != nil {
		options.SetRouteController(controller)
	}
	return payload, options, controller, nil
}

func ignoreSyncNotFound(err error) error {
	if apierrors.IsNotFound(err) || errors.Is(err, config.ErrNotFound) {
		return nil
	}
	return err
}
