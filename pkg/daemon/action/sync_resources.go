package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"

	clusterworkload "github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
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
	waitReady  func(context.Context, string) error
}

func (svr *Server) lifecycleResources() (*lifecycle.Manager, error) {
	if svr.IsSudo {
		return nil, errors.New("root daemon does not have a user lifecycle store")
	}
	svr.resourcesMu.Lock()
	defer svr.resourcesMu.Unlock()
	if svr.resources != nil {
		return svr.resources, nil
	}
	store := svr.resourceStore
	if store == nil {
		open := svr.openResourceStore
		if open == nil {
			open = func() (lifecycle.Store, error) {
				return lifecyclestore.OpenWithMigration(config.GetLifecycleStorePath(), config.GetDBPath())
			}
		}
		var err error
		store, err = open()
		if err != nil {
			return nil, err
		}
	}
	svr.resourceStore = store
	svr.resources = lifecycle.NewManager(store, svr.lifecycleAdapters())
	return svr.resources, nil
}

func (svr *Server) syncWorkloads(session *SessionLifecycle, req *rpc.SyncRequest, connectionID string) error {
	releaseAdmission, err := svr.admitMutation()
	if err != nil {
		session.Teardown()
		return err
	}
	defer releaseAdmission()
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
	canonical, uid, err := resolve(parent.Ctx, control, req.Namespace, workload)
	if err != nil {
		return fmt.Errorf("resolve sync source %s: %w", workload, err)
	}
	if uid == "" {
		return fmt.Errorf("resolve uid for %s: %w", workload, lifecycle.ErrResourceConflict)
	}
	connectionID := control.GetConnectionID()
	sessionID := lifecycle.StableID(connectionID, req.Namespace, canonical)
	legacySessionID := lifecycle.StableID(connectionID, canonical)
	// New identities include the workload namespace. Reuse an old v2 identity only
	// when its payload proves that both namespace and canonical source match.
	admissionSnapshot := resources.Snapshot()
	freshKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	if fresh := admissionSnapshot.Resources[freshKey]; fresh == nil || fresh.Phase == lifecycle.PhaseRemoved {
		legacyKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: legacySessionID}
		if legacy := admissionSnapshot.Resources[legacyKey]; legacy != nil && legacy.Phase != lifecycle.PhaseRemoved {
			var previous lifecyclestore.SyncPayload
			if err = json.Unmarshal(legacy.DomainRef.Payload, &previous); err != nil {
				return fmt.Errorf("decode existing sync %s: %w", canonical, err)
			}
			previousNamespace := previous.WorkloadNamespace
			if previousNamespace == "" {
				previousNamespace = control.GetWorkloadNamespace()
			}
			if previousNamespace == req.Namespace && (previous.Source == "" || previous.Source == canonical) {
				sessionID = legacySessionID
			}
		}
	}
	displayRequests := []string{workload}
	unlock := svr.lockSyncAdmission(sessionID)
	defer unlock()
	sessionKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncSession, ID: sessionID}
	operationID := uuid.NewString()
	snapshot := resources.Snapshot()
	existing := snapshot.Resources[sessionKey]
	cloneKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncClone, ID: sessionID}
	existingClone := snapshot.Resources[cloneKey]
	if existingClone != nil && existingClone.Phase == lifecycle.PhaseRemoved {
		existingClone = nil
	}
	if existing != nil && existing.Phase != lifecycle.PhaseRemoved {
		var previous lifecyclestore.SyncPayload
		if err = json.Unmarshal(existing.DomainRef.Payload, &previous); err != nil {
			return fmt.Errorf("decode existing sync %s: %w", canonical, err)
		}
		if previous.SourceUID != "" && previous.SourceUID != uid {
			return fmt.Errorf("sync source %s changed UID: %w", canonical, lifecycle.ErrResourceConflict)
		}
		displayRequests = previous.Workloads
		if existing.Phase == lifecycle.PhaseActive && existing.OperationID != operationID {
			return fmt.Errorf("sync source %s: %w", canonical, lifecycle.ErrAlreadyExists)
		}
		if existing.Phase != lifecycle.PhaseActive && existing.OperationID != "" {
			operationID = existing.OperationID
		}
	} else {
		for _, options := range control.GetSyncSessions() {
			if options == nil || !slices.Contains(options.Workloads, canonical) {
				continue
			}
			namespace := options.WorkloadNamespace
			if namespace == "" {
				namespace = control.GetWorkloadNamespace()
			}
			if namespace == req.Namespace {
				return fmt.Errorf("sync source %s: %w", canonical, lifecycle.ErrAlreadyExists)
			}
		}
	}

	runtime := svr.getSyncRuntime(sessionID)
	rebuiltRuntime := existing != nil && existing.Phase != lifecycle.PhaseRemoved && runtime == nil
	if existing != nil && existing.Phase != lifecycle.PhaseRemoved && runtime != nil {
		// A retry of the same pending session keeps its clone, workers and parent.
		// Never replace them with an empty runtime that would generate another clone.
		adoptSyncClone(runtime, canonical, existingClone)
	} else {
		options := newSyncOptions(req, canonical)
		// Only a genuinely new session uses the current request for display. A
		// rebuilt runtime inherits the persisted identity before publication.
		options.RequestWorkloads = syncDisplayIdentity(canonical, displayRequests)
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
		runtime = &syncRuntime{options: options, controller: controller, session: sourceSession, parent: parent, image: req.Image}
		adoptSyncClone(runtime, canonical, existingClone)
		svr.setSyncRuntime(sessionID, runtime)
		created[sessionID] = struct{}{}
	}
	options := runtime.options
	options.SetRouteController(controller)
	options.ConnectionID = connectionID
	options.SyncSessionID = sessionID
	options.OwnerID = control.GetOwnerID()

	presented := syncDisplayIdentity(canonical, options.RequestWorkloads)
	extraRoute := handler.ParseExtraRouteFromRPC(req.ExtraRoute)
	payload := lifecyclestore.SyncPayload{
		WorkloadNamespace: req.Namespace, ManagerNamespace: control.GetManagerNamespace(),
		Headers: maps.Clone(req.Headers), Workloads: slices.Clone(presented),
		ExtraRouteInfo:  lifecyclestore.RoutePayload{ExtraCIDR: slices.Clone(extraRoute.ExtraCIDR), ExtraDomain: slices.Clone(extraRoute.ExtraDomain), ExtraNodeIP: extraRoute.ExtraNodeIP},
		TargetContainer: req.TargetContainer, TargetImage: req.TargetImage, TargetWorkloadNames: map[string]string{},
		OriginKubeconfigPath: req.OriginKubeconfigPath, LocalDir: req.LocalDir, RemoteDir: req.RemoteDir,
		Source: canonical, SourceUID: uid, SessionID: sessionID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		svr.removeSyncRuntime(sessionID)
		runtime.session.Teardown()
		return fmt.Errorf("encode sync %s: %w", canonical, err)
	}
	domain := lifecycle.DomainRef{Type: "sync", Version: 1, Payload: raw}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: control.GetManagerNamespace() + "/" + config.ConfigMapPodTrafficManager}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindSyncRoute, ID: sessionID}
	records := []lifecycle.ResourceRecord{
		{Key: sessionKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
		{Key: cloneKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
		{Key: routeKey, Scope: lifecycle.ScopeCluster, Owner: &sessionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey, cloneKey}, Phase: lifecycle.PhaseCreating, RecoveryPolicy: lifecycle.ObserveOnly, DomainRef: domain, OperationID: operationID},
	}
	if existing != nil {
		records[0].ObjectRef = existing.ObjectRef
	}
	if existingClone != nil {
		records[1].ObjectRef = existingClone.ObjectRef
	}
	if existingRoute := snapshot.Resources[routeKey]; existingRoute != nil && existingRoute.Phase != lifecycle.PhaseRemoved {
		records[2].ObjectRef = existingRoute.ObjectRef
	}
	if err = resources.EnsureGraph(parent.Ctx, records); err != nil {
		if resources.Snapshot().Resources[sessionKey] == nil {
			svr.removeSyncRuntime(sessionID)
			runtime.session.Teardown()
		}
		return fmt.Errorf("sync %s: %w", canonical, err)
	}
	clone := resources.Snapshot().Resources[cloneKey]
	if clone == nil || clone.ObjectRef.Path == "" {
		return fmt.Errorf("sync clone for workload %s not found", canonical)
	}
	if options.TargetWorkloadNames == nil {
		options.TargetWorkloadNames = map[string]string{}
	}
	options.TargetWorkloadNames[canonical] = clone.ObjectRef.Path
	if rebuiltRuntime || control.GetSyncSessions()[sessionID] == nil {
		controller.SetSyncSession(sessionID, options)
	}
	return nil
}

func syncDisplayIdentity(canonical string, requested []string) []string {
	if len(requested) == 1 {
		return slices.Clone(requested)
	}
	return []string{canonical}
}

func newSyncOptions(req *rpc.SyncRequest, canonical string) *handler.SyncOptions {
	return &handler.SyncOptions{
		WorkloadNamespace: req.Namespace, Headers: maps.Clone(req.Headers), Workloads: []string{canonical}, RequestWorkloads: []string{canonical},
		ExtraRouteInfo: *handler.ParseExtraRouteFromRPC(req.ExtraRoute), OriginKubeconfigPath: req.OriginKubeconfigPath,
		TargetContainer: req.TargetContainer, TargetImage: req.TargetImage, TargetWorkloadNames: map[string]string{},
		LocalDir: req.LocalDir, RemoteDir: req.RemoteDir,
	}
}

func adoptSyncClone(runtime *syncRuntime, source string, clone *lifecycle.ResourceRecord) {
	if runtime == nil || clone == nil || clone.ObjectRef.IsZero() {
		return
	}
	target := clone.ObjectRef.Path
	if target == "" && clone.ObjectRef.Name != "" {
		if resource, name, found := strings.Cut(clone.ObjectRef.Name, "/"); found && resource != "" && name != "" && !strings.Contains(name, "/") {
			// Legacy CloneRef.Name sometimes retained the complete resource/name.
			target = clone.ObjectRef.Name
		} else if !strings.Contains(clone.ObjectRef.Name, "/") {
			kind := source
			if slash := strings.Index(kind, "/"); slash >= 0 {
				kind = kind[:slash]
			}
			target = kind + "/" + clone.ObjectRef.Name
		}
	}
	if target == "" {
		return
	}
	if runtime.options.TargetWorkloadNames == nil {
		runtime.options.TargetWorkloadNames = map[string]string{}
	}
	runtime.options.TargetWorkloadNames[source] = target
	runtime.cloneReady = runtime.cloneReady || clone.Phase == lifecycle.PhaseActive
}

func resolveSyncSource(ctx context.Context, control *handler.ConnectOptions, namespace, workload string) (string, string, error) {
	kubeconfig, _, err := util.ConvertToKubeConfigBytes(control.GetFactory())
	if err != nil {
		return "", "", fmt.Errorf("serialize retained kubeconfig: %w", err)
	}
	factory := util.InitFactoryByBytes(kubeconfig, namespace)
	_, controller, err := clusterworkload.GetTopOwnerObject(ctx, factory, namespace, workload)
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

// lockSyncAdmission serializes validation, runtime ownership, graph creation,
// and final public publication for one source. A competing request revalidates
// the fresh Store snapshot only after the admitted operation has completed.
func (svr *Server) lockSyncAdmission(sessionID string) func() {
	svr.syncAdmissionMu.Lock()
	if svr.syncAdmission == nil {
		svr.syncAdmission = map[string]*sync.Mutex{}
	}
	lock := svr.syncAdmission[sessionID]
	if lock == nil {
		lock = &sync.Mutex{}
		svr.syncAdmission[sessionID] = lock
	}
	svr.syncAdmissionMu.Unlock()
	lock.Lock()
	return lock.Unlock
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
	adoptSyncClone(runtime, payload.Source, record)
	target := runtime.options.TargetWorkloadNames[payload.Source]
	if target != "" {
		return observeExistingSyncClone(ctx, runtime, record, payload.WorkloadNamespace, target)
	}
	err = runtime.options.DoSync(ctx, runtime.image)
	target = runtime.options.TargetWorkloadNames[payload.Source]
	if target == "" {
		return lifecycle.Observation{}, err
	}
	if err != nil {
		observation := syncCloneReference(payload.WorkloadNamespace, target)
		return observation, err
	}
	return observeExistingSyncClone(ctx, runtime, record, payload.WorkloadNamespace, target)
}

func (svr *Server) observeSyncResource(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	fallback := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}
	if record.Key.Kind != lifecycle.KindSyncClone || record.ObjectRef.IsZero() {
		return fallback, nil
	}
	payload, err := syncPayload(record)
	if err != nil {
		return fallback, err
	}
	runtime := svr.getSyncRuntime(payload.SessionID)
	if runtime == nil {
		return fallback, nil
	}
	adoptSyncClone(runtime, payload.Source, record)
	target := runtime.options.TargetWorkloadNames[payload.Source]
	if target == "" {
		return fallback, nil
	}
	return observeExistingSyncClone(ctx, runtime, record, payload.WorkloadNamespace, target)
}

type syncRecoveryObservationKey struct{}

func withSyncRecoveryObservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, syncRecoveryObservationKey{}, true)
}

func isSyncRecoveryObservation(ctx context.Context) bool {
	recovering, _ := ctx.Value(syncRecoveryObservationKey{}).(bool)
	return recovering
}

func observeExistingSyncClone(ctx context.Context, runtime *syncRuntime, record *lifecycle.ResourceRecord, namespace, target string) (lifecycle.Observation, error) {
	observation := syncCloneReference(namespace, target)
	if !record.ObjectRef.IsZero() {
		observation.ObjectRef = record.ObjectRef
	}
	if isSyncRecoveryObservation(ctx) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, config.ManagerServiceGetTimeout)
		defer cancel()
	}
	info, err := clusterworkload.GetUnstructuredObjectWithContext(ctx, runtime.options.GetFactory(), namespace, target)
	if err != nil {
		return observation, err
	}
	object, ok := info.Object.(*unstructured.Unstructured)
	if !ok {
		return observation, fmt.Errorf("observe sync clone %s: unexpected object type %T", target, info.Object)
	}
	uid := string(object.GetUID())
	if uid == "" {
		return observation, errors.New("sync clone UID is empty")
	}
	if expected := record.ObjectRef.UID; expected != "" && expected != uid {
		return observation, fmt.Errorf("sync clone %s changed UID: %w", target, lifecycle.ErrResourceConflict)
	}
	observation.ObjectRef.Name = info.Name
	observation.ObjectRef.UID = uid
	labelsMap := object.GetLabels()
	originName, cloneName := labelsMap["origin-workload"], labelsMap["owner-ref"]
	if originName == "" || cloneName == "" || labelsMap[config.ManageBy] != config.ConfigMapPodTrafficManager {
		return observation, errors.New("sync clone generated labels are incomplete")
	}
	selector := fields.SelectorFromSet(handler.SyncPodSelectorLabels(originName, cloneName)).String()
	if isSyncRecoveryObservation(ctx) {
		clientset := runtime.options.GetClientset()
		if clientset == nil {
			return observation, errors.New("sync clone kubernetes client is not initialized")
		}
		if _, err = clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector}); err != nil {
			return observation, err
		}
		// The clone may exist and be Ready, but no Syncthing worker survived the
		// user-daemon restart. Startup observes once and never waits for readiness.
		observation.Health = lifecycle.HealthUnhealthy
		return observation, nil
	}
	waitReady := runtime.waitReady
	if waitReady == nil {
		waitReady = func(ctx context.Context, selector string) error {
			clientset := runtime.options.GetClientset()
			if clientset == nil {
				return errors.New("sync clone kubernetes client is not initialized")
			}
			return clusterworkload.WaitPodReady(ctx, clientset.CoreV1(), namespace, selector, "")
		}
	}
	if err = waitReady(ctx, selector); err != nil {
		return observation, err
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
