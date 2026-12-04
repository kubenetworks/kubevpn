package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// controlSessionOperation carries the live RPC and prepared control session into
// ConnectionAdapter.Ensure. It is operation-scoped so the Server-wide adapter
// registry never retains a caller's stream, logger, or cancellation context.
type connectionPublicationEvidence struct {
	managerPartial  bool
	rootEstablished bool
}

func (e connectionPublicationEvidence) hasSideEffects() bool {
	return e.managerPartial || e.rootEstablished
}

type controlSessionOperation struct {
	req           *rpc.ConnectRequest
	resp          rpc.Daemon_ConnectServer
	logger        *log.Logger
	cli           rpc.DaemonClient
	session       *SessionLifecycle
	connect       *handler.ConnectOptions
	resolvedBytes []byte
	connResp      *grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse]
	connRespMu    *sync.Mutex
	evidenceMu    sync.RWMutex
	evidence      connectionPublicationEvidence
}

func (o *controlSessionOperation) markManagerMutation() {
	o.evidenceMu.Lock()
	o.evidence.managerPartial = true
	o.evidenceMu.Unlock()
}

func (o *controlSessionOperation) markRootDispatched() {
	o.evidenceMu.Lock()
	o.evidence.rootEstablished = true
	o.evidenceMu.Unlock()
}

func (o *controlSessionOperation) publicationEvidence() connectionPublicationEvidence {
	o.evidenceMu.RLock()
	defer o.evidenceMu.RUnlock()
	return o.evidence
}

type controlSessionOperationKey struct{}

func withControlSessionOperation(ctx context.Context, operation *controlSessionOperation) context.Context {
	return context.WithValue(ctx, controlSessionOperationKey{}, operation)
}

func controlSessionOperationFrom(ctx context.Context) *controlSessionOperation {
	operation, _ := ctx.Value(controlSessionOperationKey{}).(*controlSessionOperation)
	return operation
}

// ConnectionAdapter adapts the real user-daemon control session to lifecycle
// graph operations. Ensure publishes an established session; Delete only invokes
// control Cleanup, leaving registry removal to successful graph completion.
type ConnectionAdapter struct {
	server  *Server
	publish func(context.Context, *controlSessionOperation) error
}

func (a ConnectionAdapter) Ensure(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	operation := controlSessionOperationFrom(ctx)
	if a.server == nil || operation == nil || operation.connect == nil {
		return lifecycle.Observation{}, errors.New("connection ensure requires a prepared control session")
	}
	connectionID := operation.connect.GetConnectionID()
	if connectionID == "" || record.Key.ID != connectionID {
		return lifecycle.Observation{}, fmt.Errorf("connection resource %s does not match prepared session %s", record.Key.ID, connectionID)
	}
	publish := a.publish
	if publish == nil {
		publish = a.server.publishControlSession
	}
	base := lifecycle.Observation{
		ObjectRef: lifecycle.ObjectRef{Name: connectionID, Path: operation.connect.GetOriginKubeconfigPath()},
		Health:    lifecycle.HealthUnknown,
	}
	publishErr := publish(ctx, operation)
	if publishErr == nil {
		operation.markRootDispatched()
	}
	evidence := operation.publicationEvidence()
	if !evidence.hasSideEffects() {
		return lifecycle.Observation{}, publishErr
	}
	graphErr := a.server.publishConnectionGraph(operation.connect, evidence)
	if err := errors.Join(publishErr, graphErr); err != nil {
		return base, err
	}
	return a.Observe(ctx, record)
}

func (a ConnectionAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.server == nil {
		return errors.New("connection adapter server is required")
	}
	connection, _ := a.server.registry.find(record.Key.ID)
	if connection == nil {
		return nil
	}
	return connection.Cleanup(ctx)
}

func (a ConnectionAdapter) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	observation := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}
	if a.server == nil {
		return observation, errors.New("connection adapter server is required")
	}
	connection, _ := a.server.registry.find(record.Key.ID)
	control, ok := connection.(*handler.ConnectOptions)
	if !ok || control == nil {
		observation.Health = lifecycle.HealthUnhealthy
		return observation, fmt.Errorf("connection %s: %w", record.Key.ID, config.ErrConnectionNotFound)
	}
	observation.ObjectRef = lifecycle.ObjectRef{Name: control.GetConnectionID(), Path: control.GetOriginKubeconfigPath()}
	observation.Health = lifecycle.HealthHealthy
	v4, v6 := resolveTunIP(control, querySudoHealth(ctx, a.server))
	observation.Attributes = map[string]string{
		"ConnectionID":      control.GetConnectionID(),
		"OwnerID":           control.GetOwnerID(),
		"ManagerNamespace":  control.GetManagerNamespace(),
		"WorkloadNamespace": control.GetWorkloadNamespace(),
		"TUNIPv4":           v4,
		"TUNIPv6":           v6,
		"SSHHosts":          joinIPHosts(control.SshHosts),
		"SocksListenAddr":   control.GetSocksListenAddr(),
	}
	return observation, nil
}

func joinIPHosts(hosts []net.IP) string {
	values := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if host != nil {
			values = append(values, host.String())
		}
	}
	return strings.Join(values, ",")
}

func (svr *Server) prepareConnectionResource(control *handler.ConnectOptions) (lifecycle.ResourceRecord, error) {
	if svr.resourceStore == nil {
		return lifecycle.ResourceRecord{}, errors.New("connection lifecycle store is not initialized")
	}
	connectionID := control.GetConnectionID()
	managerNamespace := control.GetManagerNamespace()
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: managerNamespace + "/" + config.ConfigMapPodTrafficManager}
	extraRoute := control.ExtraRouteInfo
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: append([]byte(nil), control.GetRequestRaw()...), ManagerNamespace: managerNamespace,
		WorkloadNamespace: control.GetWorkloadNamespace(),
		ExtraRouteInfo: lifecyclestore.RoutePayload{
			ExtraCIDR: slices.Clone(extraRoute.ExtraCIDR), ExtraDomain: slices.Clone(extraRoute.ExtraDomain), ExtraNodeIP: extraRoute.ExtraNodeIP,
		},
		OriginKubeconfigPath: control.GetOriginKubeconfigPath(), Image: control.Image,
		ImagePullSecretName: control.ImagePullSecretName, OwnerID: control.GetOwnerID(), ConnectionID: connectionID,
	})
	if err != nil {
		return lifecycle.ResourceRecord{}, err
	}
	if err = svr.resourceStore.Update(func(state *lifecycle.State) error {
		manager := state.Resources[managerKey]
		if manager == nil || manager.Phase == lifecycle.PhaseRemoved {
			state.Resources[managerKey] = &lifecycle.ResourceRecord{
				Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown,
				RecoveryPolicy: lifecycle.Recreate,
				ObjectRef:      lifecycle.ObjectRef{Namespace: managerNamespace, Name: config.ConfigMapPodTrafficManager},
			}
		}
		return nil
	}); err != nil {
		return lifecycle.ResourceRecord{}, err
	}
	return lifecycle.ResourceRecord{
		Key: lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}, Scope: lifecycle.ScopeDaemon,
		Requires: []lifecycle.ResourceKey{managerKey}, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
		ObjectRef: lifecycle.ObjectRef{Name: connectionID, Path: control.GetOriginKubeconfigPath()},
		DomainRef: lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload},
	}, nil
}

// publishConnectionGraph retains the root and optional SOCKS references created
// by the existing connect flow. TrafficManager is a shared requirement and is
// deliberately neither owned nor deleted here.
func (svr *Server) publishConnectionGraph(control *handler.ConnectOptions, evidence connectionPublicationEvidence) error {
	if svr.resourceStore == nil {
		return errors.New("connection lifecycle store is not initialized")
	}
	connectionID := control.GetConnectionID()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: connectionID}
	socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: connectionID}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: control.GetManagerNamespace() + "/" + config.ConfigMapPodTrafficManager}
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: connectionID}

	var socksDomain lifecycle.DomainRef
	if control.GetSocksListenAddr() != "" {
		raw, err := json.Marshal(lifecyclestore.SocksPayload{SocksListenAddr: control.GetSocksListenAddr(), SocksEgress: control.GetSocksEgress()})
		if err != nil {
			return err
		}
		socksDomain = lifecycle.DomainRef{Type: "socks", Version: 1, Payload: raw}
	}
	return svr.resourceStore.Update(func(state *lifecycle.State) error {
		connection := state.Resources[connectionKey]
		if connection == nil {
			return fmt.Errorf("connection %s is not initialized", connectionID)
		}
		if state.Resources[managerKey] == nil {
			return fmt.Errorf("required resource %s not found", managerKey.String())
		}
		if evidence.rootEstablished {
			state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{
				Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: connectionResourceKeyPointer(connectionKey),
				Phase: lifecycle.PhaseActive, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
				ObjectRef: lifecycle.ObjectRef{Name: connectionID},
			}
			// Until proxy admission publishes per-attachment records, this owner-scoped
			// aggregate preserves the existing leave-all-before-root teardown guarantee.
			state.Resources[proxyKey] = &lifecycle.ResourceRecord{
				Key: proxyKey, Scope: lifecycle.ScopeCluster, Owner: connectionResourceKeyPointer(connectionKey),
				Requires: []lifecycle.ResourceKey{dataPlaneKey, managerKey}, Phase: lifecycle.PhaseActive,
				Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.ObserveOnly,
				ObjectRef: lifecycle.ObjectRef{Namespace: control.GetManagerNamespace(), Name: config.ConfigMapPodTrafficManager},
			}
		}
		if evidence.rootEstablished && control.GetSocksListenAddr() != "" {
			state.Resources[socksKey] = &lifecycle.ResourceRecord{
				Key: socksKey, Scope: lifecycle.ScopeDaemon, Owner: connectionResourceKeyPointer(connectionKey), Requires: []lifecycle.ResourceKey{dataPlaneKey},
				Phase: lifecycle.PhaseActive, Health: lifecycle.HealthHealthy, RecoveryPolicy: lifecycle.Recreate,
				ObjectRef: lifecycle.ObjectRef{Name: control.GetSocksListenAddr()}, DomainRef: socksDomain,
			}
		}
		return nil
	})
}

// lifecycleAdapters is the production user-daemon registry. Creation of proxy,
// SOCKS, and root children remains in the existing connect/admission flow.
func (svr *Server) lifecycleAdapters() map[lifecycle.Kind]lifecycle.Adapter {
	hooks := resourceadapter.SyncHooks{
		EnsureClone: svr.ensureSyncClone,
		EnsureRoute: svr.ensureSyncRoute,
		DeleteRoute: svr.deleteSyncRoute,
		DeleteClone: svr.deleteSyncClone,
		StopWorkers: svr.stopSyncWorkers,
		Observe:     svr.observeSyncResource,
	}
	return map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindConnection: ConnectionAdapter{server: svr},
		lifecycle.KindDataPlane:  resourceadapter.RootDataPlane{Client: rootDataPlaneClient{server: svr}},
		lifecycle.KindProxyAttachment: resourceadapter.ProxyAttachment{
			EnsureFunc: func(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
				operation := proxyAdmissionOperationFrom(ctx)
				if operation == nil || operation.controller == nil {
					return lifecycle.Observation{}, errors.New("proxy admission operation is required")
				}
				observation := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: lifecycle.HealthHealthy, Revision: record.Revision}
				err := operation.controller.CreateRemoteInboundPod(ctx, operation.namespace, operation.workloads, operation.headers, operation.portMap, operation.image, operation.tunV4, operation.tunV6)
				return observation, err
			},
			Leave: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
				if record.Owner == nil {
					return errors.New("proxy attachment connection owner is required")
				}
				connection, _ := svr.registry.find(record.Owner.ID)
				controller, ok := connection.(handler.ProxyController)
				if !ok {
					return nil
				}
				return controller.LeaveAllProxyResources(ctx)
			},
			ObserveFunc: observeStoredConnectionResource,
		},
		lifecycle.KindManagedSOCKS: resourceadapter.ManagedSOCKS{
			Stop: func(_ context.Context, record *lifecycle.ResourceRecord) error {
				connection, _ := svr.registry.find(record.Key.ID)
				if control, ok := connection.(*handler.ConnectOptions); ok {
					control.ReplaceSocksStop(nil)
				}
				return nil
			},
			ObserveFunc: observeStoredConnectionResource,
		},
		lifecycle.KindRoute: resourceadapter.Route{
			Apply: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
				return svr.applyStoredRoute(ctx, record, rpc.RouteType_ROUTE_ADD)
			},
			Remove: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
				return svr.applyStoredRoute(ctx, record, rpc.RouteType_ROUTE_DELETE)
			},
		},
		lifecycle.KindSyncSession:    resourceadapter.SyncAdapter{Hooks: hooks},
		lifecycle.KindSyncClone:      resourceadapter.SyncCloneAdapter{Hooks: hooks},
		lifecycle.KindSyncRoute:      resourceadapter.SyncRouteAdapter{Hooks: hooks},
		lifecycle.KindTrafficManager: resourceadapter.TrafficManagerAdapter{},
	}
}

func observeStoredConnectionResource(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
}

// rootDataPlaneClient resolves the current peer only when RootDataPlane.Delete
// runs. Opening/recovering the user Store therefore never requires root startup.
type rootDataPlaneClient struct {
	rpc.DaemonClient
	server *Server
}

func (c rootDataPlaneClient) Disconnect(ctx context.Context, opts ...grpc.CallOption) (rpc.Daemon_DisconnectClient, error) {
	if c.server == nil || c.server.GetClient == nil {
		return nil, errors.New("sudo daemon client is not configured")
	}
	client, err := c.server.GetClient(true)
	if err != nil {
		return nil, err
	}
	return client.Disconnect(ctx, opts...)
}

func connectionResourceKeyPointer(key lifecycle.ResourceKey) *lifecycle.ResourceKey { return &key }

var _ lifecycle.Adapter = ConnectionAdapter{}
