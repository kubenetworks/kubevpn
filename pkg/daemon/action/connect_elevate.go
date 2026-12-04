package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/manager"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/localproxy"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// defaultSocksListen is the fallback listen address for the managed SOCKS5 proxy.
const defaultSocksListen = "127.0.0.1:1080"

func (svr *Server) redirectConnectToSudoDaemon(req *rpc.ConnectRequest, resp rpc.Daemon_ConnectServer, logger *log.Logger) (err error) {
	releaseAdmission, err := svr.admitMutation()
	if err != nil {
		return err
	}
	defer releaseAdmission()
	operation, err := svr.ensureControlSession(req, resp, logger)
	if err != nil {
		return err
	}
	connect, session := operation.connect, operation.session
	retainingExisting := false
	defer func() {
		if err != nil && !retainingExisting {
			_ = connect.Cleanup(plog.WithLogger(context.Background(), logger))
			session.Cancel()
		}
	}()

	// Preserve the existing decision/publication serialization and root idempotency.
	svr.connectMu.Lock()
	defer svr.connectMu.Unlock()
	existing, _ := svr.registry.find(connect.ConnectionID)
	if existing != nil {
		// This temporary session never owned the existing proxy/sync resources.
		// Even on RPC failure, only retire its SSH tunnel/logger, not control state.
		retainingExisting = true
		defer session.Teardown()
		if err = svr.recoverDataPlane(resp.Context(), req, existing, resp, operation.cli, operation.connResp, operation.connRespMu); err != nil {
			return err
		}
		// The temporary session is torn down on return, so a replacement SOCKS
		// listener must be owned by the retained control session instead.
		socksCtx := plog.WithLogger(context.Background(), logger)
		control, ok := existing.(*handler.ConnectOptions)
		if !ok {
			return fmt.Errorf("connection %s is not a control session", existing.GetConnectionID())
		}
		previousSocks := control.GetSocksListenAddr()
		if err = reconcileManagedSocksProxy(socksCtx, existing, req, isConnectionRestore(resp.Context())); err != nil {
			return err
		}
		if previousSocks == "" && control.GetSocksListenAddr() != "" {
			if err = svr.persistManagedSocksConfiguration(existing); err != nil {
				control.ReplaceSocksStop(nil)
				return err
			}
		}
		if err = svr.selectConnection(existing); err != nil {
			return err
		}
		logger.Infof("Connected with cluster")
		return resp.Send(&rpc.ConnectResponse{ConnectionID: connect.ConnectionID})
	}

	resources, err := svr.lifecycleResources()
	if err != nil {
		return err
	}
	record, err := svr.prepareConnectionResource(connect)
	if err != nil {
		return err
	}
	_, err = resources.Ensure(withControlSessionOperation(session.Ctx, operation), record)
	if err != nil || isConnectionRestore(resp.Context()) {
		return err
	}
	return svr.selectConnection(connect)
}

// ensureControlSession performs SSH/kubeconfig resolution, control-client setup,
// and identity generation without publishing the session or changing root state.
func (svr *Server) ensureControlSession(req *rpc.ConnectRequest, resp rpc.Daemon_ConnectServer, logger *log.Logger) (operation *controlSessionOperation, err error) {
	cli, err := svr.GetClient(true)
	if err != nil {
		return nil, fmt.Errorf("sudo daemon not start: %w", err)
	}
	session := NewSessionLifecycle(logger)
	reqBytes, _ := proto.Marshal(req)
	ownerID := req.OwnerID
	if ownerID == "" {
		// Stable per-(machine, OS user) ID so a client reconnects to the same
		// TUN IP instead of a fresh random one each time.
		ownerID = config.GetClientID()
	}
	connect := &handler.ConnectOptions{
		ManagerNamespace:     req.Namespace,
		WorkloadNamespace:    req.Namespace,
		ExtraRouteInfo:       *handler.ParseExtraRouteFromRPC(req.ExtraRoute),
		OriginKubeconfigPath: req.OriginKubeconfigPath,
		RequestRaw:           reqBytes,
		OwnerID:              ownerID,
		Image:                req.Image,
		ImagePullSecretName:  req.ImagePullSecretName,
	}
	connect.AddRollbackFunc(func() error {
		session.Teardown()
		return nil
	})
	defer func() {
		if err != nil {
			_ = connect.Cleanup(plog.WithLogger(context.Background(), logger))
			session.Cancel()
		}
	}()

	// User daemon (control plane): the kubeconfig feeds the in-process Factory and
	// is forwarded (as bytes) to the sudo daemon — no temp file needed on this side.
	// SSH still establishes the tunnel; resolvedBytes point at the local endpoint.
	resolvedBytes, err := resolveKubeconfigBytes(session.Ctx, req.SshJump, req.KubeconfigBytes, true)
	if err != nil {
		return nil, err
	}
	if sshConf := parseSshFromRPC(req.SshJump); !sshConf.IsEmpty() {
		connect.SshHosts = sshConf.Host()
	}

	connResp := new(grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse])
	connRespMu := new(sync.Mutex)
	go func() {
		var s rpc.Cancel
		if recvErr := resp.RecvMsg(&s); recvErr != nil {
			return
		}
		connRespMu.Lock()
		cr := *connResp
		connRespMu.Unlock()
		if cr != nil {
			_ = cr.SendMsg(&s)
		} else {
			session.Cancel()
		}
	}()
	if err = connect.InitClient(util.InitFactoryByBytes(resolvedBytes, req.Namespace)); err != nil {
		return nil, err
	}

	plog.StepTitle(session.Ctx, "Connecting to the cluster ...")
	if err = svr.detectAndSetManagerNamespace(session.Ctx, req, connect, logger); err != nil {
		return nil, err
	}
	connect.ConnectionID, err = util.GetConnectionID(context.Background(), connect.K8sClient.GetClientset().CoreV1().Namespaces(), connect.ManagerNamespace)
	if err != nil {
		return nil, err
	}
	// Tag all downstream logs (forward-to-sudo, health checks) with the connection
	// ID so concurrent connects can be told apart in the shared user daemon log file.
	session.Ctx = plog.WithField(session.Ctx, LogFieldConnID, connect.ConnectionID)
	return &controlSessionOperation{
		req: req, resp: resp, logger: logger, cli: cli, session: session, connect: connect,
		resolvedBytes: resolvedBytes, connResp: connResp, connRespMu: connRespMu,
	}, nil
}

// publishControlSession completes the existing control/root establishment flow
// and publishes the real control session to the runtime registry.
func (svr *Server) publishControlSession(ctx context.Context, operation *controlSessionOperation) error {
	if operation == nil || operation.connect == nil || operation.session == nil || operation.connResp == nil || operation.connRespMu == nil {
		return errors.New("incomplete control session operation")
	}
	return svr.forwardConnectToSudo(
		ctx, operation.req, operation.connect, operation.resp, operation.cli, operation.connResp, operation.connRespMu,
		operation.resolvedBytes, operation.connect.GetConnectionID(), operation.logger,
	)
}

// recoverDataPlane preserves the control session (including its SSH API tunnel)
// while rebuilding only a missing/terminated root session. A failed probe is not
// evidence of termination; leave all existing state untouched and return the error.
func (svr *Server) recoverDataPlane(ctx context.Context, req *rpc.ConnectRequest, existing handler.Connection, resp rpc.Daemon_ConnectServer, cli rpc.DaemonClient, connResp *grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse], connRespMu *sync.Mutex) error {
	statusCtx, cancel := context.WithTimeout(ctx, config.SudoStatusTimeout)
	state, err := cli.Status(statusCtx, &rpc.StatusRequest{ConnectionIDs: []string{existing.GetConnectionID()}})
	cancel()
	if err != nil {
		return fmt.Errorf("failed to query data-plane session: %w", err)
	}
	for _, entry := range state.GetList() {
		if entry.ConnectionID == existing.GetConnectionID() && (entry.Status == StatusOk || entry.Status == StatusUnhealthy) {
			return nil
		}
	}

	// Replay the original options, but serialize the retained factory: RequestRaw
	// predates SSH rewriting and the new request may use a temporary local port.
	recovery := proto.Clone(req).(*rpc.ConnectRequest)
	if control, ok := existing.(*handler.ConnectOptions); ok && len(control.GetRequestRaw()) != 0 {
		recovery = &rpc.ConnectRequest{}
		if err := proto.Unmarshal(control.GetRequestRaw(), recovery); err != nil {
			return fmt.Errorf("failed to restore connection request: %w", err)
		}
	}
	control, ok := existing.(*handler.ConnectOptions)
	if !ok {
		return fmt.Errorf("connection %s is not a control session", existing.GetConnectionID())
	}
	bytes, _, err := util.ConvertToKubeConfigBytes(control.GetFactory())
	if err != nil {
		return fmt.Errorf("failed to serialize retained kubeconfig: %w", err)
	}
	recovery.KubeconfigBytes = string(bytes)
	recovery.OwnerID = existing.GetOwnerID()
	recovery.ConnectionID = existing.GetConnectionID()
	recovery.ManagerNamespace = existing.GetManagerNamespace()
	recovery.Namespace = existing.GetWorkloadNamespace()
	recovery.Level = req.Level
	cr, err := cli.Connect(ctx)
	if err != nil {
		return err
	}
	defer cr.CloseSend()
	connRespMu.Lock()
	*connResp = cr
	connRespMu.Unlock()
	if err := cr.Send(recovery); err != nil {
		return err
	}
	return grpcutil.CopyGRPCStream[rpc.ConnectResponse](cr, resp)
}

// detectAndSetManagerNamespace resolves the traffic manager namespace, falling
// back to the request namespace when no existing manager is found.
func (svr *Server) detectAndSetManagerNamespace(ctx context.Context, req *rpc.ConnectRequest, connect *handler.ConnectOptions, logger *log.Logger) error {
	if req.ManagerNamespace == "" {
		var err error
		req.ManagerNamespace, err = manager.DetectManagerNamespace(plog.WithLogger(ctx, logger), connect.GetFactory(), req.Namespace)
		if err != nil {
			return err
		}
	}
	if req.ManagerNamespace == "" {
		// No existing manager found anywhere: fall back to the request namespace.
		plog.StepDone(plog.WithLogger(ctx, logger), "Using namespace %q", req.Namespace)
		req.ManagerNamespace = req.Namespace
	} else {
		plog.StepDone(plog.WithLogger(ctx, logger), "Using manager namespace %q", req.ManagerNamespace)
	}
	// Keep the user-daemon ConnectOptions and the request forwarded to the root
	// daemon in lock-step: both must carry the SAME resolved namespace. Assign it
	// explicitly here rather than relying on the struct's initial ManagerNamespace,
	// so the two daemons can never diverge if that initialization changes.
	connect.ManagerNamespace = req.ManagerNamespace
	return nil
}

// forwardConnectToSudo rents an IP, forwards the connect request to the sudo
// daemon, streams the response back to the caller, and starts health checks.
func (svr *Server) forwardConnectToSudo(
	ctx context.Context,
	req *rpc.ConnectRequest,
	connect *handler.ConnectOptions,
	resp rpc.Daemon_ConnectServer,
	cli rpc.DaemonClient,
	connResp *grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse],
	connRespMu *sync.Mutex,
	kubeconfigBytes []byte,
	connectionID string,
	logger *log.Logger,
) error {
	socksProxy, err := prepareManagedSocksProxyForConnect(ctx, connect, req, isConnectionRestore(resp.Context()))
	if err != nil {
		return err
	}
	if operation := controlSessionOperationFrom(ctx); operation != nil {
		// Manager creation/upgrade may have committed cluster objects even when
		// the following call or stream fails.
		operation.evidence.managerPartial = true
	}
	if err := connect.CreateOutboundPod(ctx); err != nil {
		return err
	}
	if err := connect.UpgradeDeploy(ctx); err != nil {
		return err
	}

	// Warm the control-plane ConfigMap informer now that the traffic manager (and its
	// ConfigMap) exists, so later status reads are cache-served. The store has no live-API
	// fallback, so fail fast rather than register a connection whose cache never warms:
	// CreateOutboundPod/UpgradeDeploy just succeeded, so a sync failure here means the API
	// became unreachable and the connection would be unusable anyway.
	if err := connect.EnsureConfigMapSynced(ctx); err != nil {
		return fmt.Errorf("failed to warm traffic manager ConfigMap cache: %w", err)
	}

	// Forward the already-resolved (SSH-rewritten) bytes to the sudo daemon, which
	// builds its own in-process Factory from them — no bytes->file->bytes round-trip.
	req.KubeconfigBytes = string(kubeconfigBytes)
	req.OwnerID = connect.OwnerID
	req.ConnectionID = connectionID
	cr, err := cli.Connect(context.Background())
	if err != nil {
		return err
	}
	connRespMu.Lock()
	*connResp = cr
	connRespMu.Unlock()
	err = cr.Send(req)
	if err != nil {
		return err
	}
	if operation := controlSessionOperationFrom(ctx); operation != nil {
		// Once the root request is dispatched, a stream failure cannot prove that
		// no DataSession was established. Retain the idempotent root cleanup ref.
		operation.evidence.rootEstablished = true
	}
	err = grpcutil.CopyGRPCStream[rpc.ConnectResponse](cr, resp)
	if err != nil {
		return err
	}

	if resp.Context().Err() != nil {
		return resp.Context().Err()
	}
	// Publish membership without selecting. The outer connect path persists and
	// publishes selection only after graph Ensure succeeds.
	svr.registry.add(connect, false)

	// The listener was bound before any cluster/TUN changes. Publish it only
	// after the data plane is live; cleanup owns cancellation and listener close.
	socksProxy.start(connect)

	// Refresh the cached sudo-daemon health snapshot so the very next status query
	// sees this connection as "connected" instead of hitting a stale (pre-connect) cache.
	svr.refreshSudoHealth(ctx)
	return resp.Send(&rpc.ConnectResponse{
		ConnectionID: connectionID,
	})
}

const connectionRestoreMetadataKey = "kubevpn-connection-restore"

// preparedSocksProxy owns a synchronously bound listener. Binding happens before
// cluster or TUN mutations so an explicit --socks failure needs no root rollback.
type preparedSocksProxy struct {
	ctx       context.Context
	cancel    context.CancelFunc
	listener  net.Listener
	connector localproxy.Connector
	egress    bool
}

func reconcileManagedSocksProxy(ctx context.Context, existing handler.Connection, req *rpc.ConnectRequest, restore bool) error {
	if !req.GetEnableSocks() {
		return nil
	}
	control, ok := existing.(*handler.ConnectOptions)
	if !ok {
		return fmt.Errorf("connection %s is not a control session", existing.GetConnectionID())
	}
	if control.GetSocksListenAddr() != "" {
		// Reconnect is idempotent and never moves a healthy listener implicitly.
		return nil
	}
	proxy, err := prepareManagedSocksProxyForConnect(ctx, control, req, restore)
	if err != nil {
		return err
	}
	if proxy != nil {
		if err = updateManagedSocksRequest(control, req); err != nil {
			control.ReplaceSocksStop(nil)
			return err
		}
	}
	proxy.start(control)
	return nil
}

func updateManagedSocksRequest(control *handler.ConnectOptions, req *rpc.ConnectRequest) error {
	persisted := &rpc.ConnectRequest{}
	if len(control.GetRequestRaw()) != 0 {
		if err := proto.Unmarshal(control.GetRequestRaw(), persisted); err != nil {
			return fmt.Errorf("decode retained connect request: %w", err)
		}
	} else {
		persisted = proto.Clone(req).(*rpc.ConnectRequest)
	}
	persisted.EnableSocks = req.GetEnableSocks()
	persisted.SocksListen = req.GetSocksListen()
	persisted.SocksEgress = req.GetSocksEgress()
	raw, err := proto.Marshal(persisted)
	if err != nil {
		return fmt.Errorf("persist managed SOCKS options: %w", err)
	}
	control.SetRequestRaw(raw)
	return nil
}

func (svr *Server) persistManagedSocksConfiguration(existing handler.Connection) error {
	control, ok := existing.(*handler.ConnectOptions)
	if !ok {
		return fmt.Errorf("connection %s is not a control session", existing.GetConnectionID())
	}
	if svr.resourceStore == nil {
		return errors.New("connection lifecycle store is not initialized")
	}
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.GetConnectionID()}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: control.GetConnectionID()}
	socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: control.GetConnectionID()}
	snapshot := svr.resourceStore.Snapshot()
	connectionRecord := snapshot.Resources[connectionKey]
	if connectionRecord == nil || connectionRecord.Phase == lifecycle.PhaseRemoved {
		return fmt.Errorf("persist SOCKS for connection %s: %w", connectionKey.ID, config.ErrConnectionNotFound)
	}
	var payload lifecyclestore.ConnectionPayload
	if len(connectionRecord.DomainRef.Payload) != 0 {
		if err := json.Unmarshal(connectionRecord.DomainRef.Payload, &payload); err != nil {
			return fmt.Errorf("decode connection payload for SOCKS: %w", err)
		}
	}
	payload.RequestRaw = control.GetRequestRaw()
	payload.ConnectionID = control.GetConnectionID()
	payload.ManagerNamespace = control.GetManagerNamespace()
	payload.WorkloadNamespace = control.GetWorkloadNamespace()
	payload.OriginKubeconfigPath = control.GetOriginKubeconfigPath()
	payload.OwnerID = control.GetOwnerID()
	connectionRaw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	socksRaw, err := json.Marshal(lifecyclestore.SocksPayload{SocksListenAddr: control.GetSocksListenAddr(), SocksEgress: control.GetSocksEgress()})
	if err != nil {
		return err
	}
	expectedConnectionRevision := connectionRecord.Revision
	var expectedSocksRevision uint64
	existingSocks := snapshot.Resources[socksKey]
	if existingSocks != nil {
		expectedSocksRevision = existingSocks.Revision
	}
	return svr.resourceStore.Update(func(state *lifecycle.State) error {
		connection := state.Resources[connectionKey]
		if connection == nil || connection.Revision != expectedConnectionRevision {
			return fmt.Errorf("persist SOCKS connection revision: %w", lifecycle.ErrResourceConflict)
		}
		socks := state.Resources[socksKey]
		if existingSocks == nil && socks != nil || existingSocks != nil && (socks == nil || socks.Revision != expectedSocksRevision) {
			return fmt.Errorf("persist SOCKS child revision: %w", lifecycle.ErrResourceConflict)
		}
		connection.DomainRef = lifecycle.DomainRef{Type: "connection", Version: 1, Payload: connectionRaw}
		connection.Revision++
		requires := []lifecycle.ResourceKey{}
		if state.Resources[dataPlaneKey] != nil {
			requires = append(requires, dataPlaneKey)
		}
		state.Resources[socksKey] = &lifecycle.ResourceRecord{
			Key: socksKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Requires: requires,
			Phase: lifecycle.PhaseActive, Health: lifecycle.HealthHealthy, RecoveryPolicy: lifecycle.Recreate,
			Revision: expectedSocksRevision + 1, ObjectRef: lifecycle.ObjectRef{Name: control.GetSocksListenAddr()},
			DomainRef: lifecycle.DomainRef{Type: "socks", Version: 1, Payload: socksRaw},
		}
		return nil
	})
}

func prepareManagedSocksProxyForConnect(ctx context.Context, connect *handler.ConnectOptions, req *rpc.ConnectRequest, restore bool) (*preparedSocksProxy, error) {
	proxy, err := prepareManagedSocksProxy(ctx, connect, req)
	if err != nil && restore {
		// A local port conflict must not tear down a healthy root session while
		// replaying persisted state. RequestRaw retains the SOCKS intent for a
		// later explicit reconnect or daemon restart.
		plog.G(ctx).Errorf("Local SOCKS proxy was not restored; continuing VPN recovery without it: %v", err)
		return nil, nil
	}
	return proxy, err
}

func prepareManagedSocksProxy(ctx context.Context, connect *handler.ConnectOptions, req *rpc.ConnectRequest) (proxy *preparedSocksProxy, err error) {
	if !req.GetEnableSocks() {
		return nil, nil
	}
	listen := req.GetSocksListen()
	if listen == "" {
		listen = defaultSocksListen
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen for local SOCKS5 proxy on %s: %w", listen, err)
	}
	defer func() {
		if err != nil {
			_ = listener.Close()
		}
	}()

	var connector localproxy.Connector
	if req.GetSocksEgress() {
		connector = localproxy.NewHostConnector()
	} else {
		restConfig, configErr := connect.GetFactory().ToRESTConfig()
		if configErr != nil {
			return nil, fmt.Errorf("build local SOCKS REST config: %w", configErr)
		}
		clusterAPI, clientset, clientErr := localproxy.NewClusterAPI(restConfig)
		if clientErr != nil {
			return nil, fmt.Errorf("build local SOCKS cluster client: %w", clientErr)
		}
		connector = &localproxy.ClusterConnector{
			Client:           clusterAPI,
			Forwarder:        localproxy.NewPodDialer(restConfig, clientset),
			RESTConfig:       restConfig,
			DefaultNamespace: connect.GetWorkloadNamespace(),
		}
	}
	socksCtx, cancel := context.WithCancel(ctx)
	proxy = &preparedSocksProxy{ctx: socksCtx, cancel: cancel, listener: listener, connector: connector, egress: req.GetSocksEgress()}
	connect.ReplaceSocksStop(func() {
		cancel()
		_ = listener.Close()
	})
	return proxy, nil
}

func (p *preparedSocksProxy) start(connect *handler.ConnectOptions) {
	if p == nil {
		return
	}
	addr := p.listener.Addr().String()
	generation := connect.SetSocksState(addr, p.egress)
	go func() {
		defer connect.ClearSocksState(generation)
		defer func() {
			p.cancel()
			_ = p.listener.Close()
		}()
		if err := localproxy.ServeSOCKS5(p.ctx, p.listener, p.connector); err != nil && !errors.Is(err, net.ErrClosed) {
			plog.G(p.ctx).Warnf("Local SOCKS proxy on %s stopped: %v", addr, err)
		}
	}()
	plog.G(p.ctx).Infof("Started managed local SOCKS5 proxy on %s (egress=%t)", addr, p.egress)
}

func isConnectionRestore(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	values := md.Get(connectionRestoreMetadataKey)
	return len(values) > 0 && values[0] == "true"
}
