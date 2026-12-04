package action

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"

	clusterworkload "github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

type proxyAdmissionOperation struct {
	controller handler.ProxyController
	namespace  string
	workloads  []string
	headers    map[string]string
	portMap    []string
	image      string
	tunV4      string
	tunV6      string
}

type proxyAdmissionOperationKey struct{}

func withProxyAdmissionOperation(ctx context.Context, operation *proxyAdmissionOperation) context.Context {
	return context.WithValue(ctx, proxyAdmissionOperationKey{}, operation)
}

func proxyAdmissionOperationFrom(ctx context.Context) *proxyAdmissionOperation {
	operation, _ := ctx.Value(proxyAdmissionOperationKey{}).(*proxyAdmissionOperation)
	return operation
}

// Proxy
//  1. if not connect to cluster
//     1.1 connect to cluster
//     1.2 proxy workloads
//  2. if already connect to cluster
//     2.1 disconnect from cluster
//     2.2 same as step 1
func (svr *Server) Proxy(resp rpc.Daemon_ProxyServer) (err error) {
	var req *rpc.ProxyRequest
	req, err = resp.Recv()
	if err != nil {
		return err
	}

	logger := newServerStreamLogger(svr.LogFile, req.Level, func(msg string) error {
		return resp.Send(&rpc.ProxyResponse{Message: msg})
	})
	ctx := plog.WithLogger(resp.Context(), logger)
	kubeconfigBytes, err := resolveKubeconfigBytes(ctx, req.SshJump, req.KubeconfigBytes, false)
	if err != nil {
		return err
	}
	connectReq := convert(req)
	reqBytes, _ := proto.Marshal(connectReq)
	connect := &handler.ConnectOptions{
		ExtraRouteInfo:       *handler.ParseExtraRouteFromRPC(req.ExtraRoute),
		OriginKubeconfigPath: req.OriginKubeconfigPath,
		Image:                req.Image,
		ImagePullSecretName:  req.ImagePullSecretName,
		RequestRaw:           reqBytes,
	}
	err = connect.InitClient(util.InitFactoryByBytes(kubeconfigBytes, req.Namespace))
	if err != nil {
		return err
	}

	var workloads []string
	workloads, _, err = clusterworkload.NormalizedResource(connect.GetFactory(), req.Namespace, req.Workloads)
	if err != nil {
		return err
	}

	var cli rpc.DaemonClient
	cli, err = svr.GetClient(false)
	if err != nil {
		return fmt.Errorf("daemon is not available: %w", err)
	}

	var connResp grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse]
	var connRespMu sync.Mutex
	cancel, cancelFunc := context.WithCancel(ctx)
	defer cancelFunc()
	go func() {
		var s rpc.Cancel
		if recvErr := resp.RecvMsg(&s); recvErr != nil {
			return
		}
		connRespMu.Lock()
		cr := connResp
		connRespMu.Unlock()
		if cr != nil {
			_ = cr.SendMsg(&s)
		}
		cancelFunc()
	}()

	plog.G(ctx).Debugf("Connecting to cluster")
	cr, connErr := cli.Connect(context.Background())
	if connErr != nil {
		return connErr
	}
	connRespMu.Lock()
	connResp = cr
	connRespMu.Unlock()
	err = connResp.Send(convert(req))
	if err != nil {
		return err
	}
	var connectionID string
	connectionID, err = grpcutil.CopyGRPCConnStream(connResp, resp)
	if err != nil {
		return err
	}
	// Tag subsequent logs with the connection ID for concurrent-op isolation.
	ctx = plog.WithField(ctx, LogFieldConnID, connectionID)

	options, _ := svr.registry.find(connectionID)
	if options == nil {
		return fmt.Errorf("failed to connect to cluster: %w", config.ErrConnectionNotFound)
	}

	defer func() {
		if err != nil {
			cleanupCtx := plog.WithLogger(context.Background(), logger)
			// Proxy historically tears down the connection it prepared on failure.
			// Keep that intentional behavior, but converge the entire graph instead
			// of bypassing root and sync ownership with the legacy helper.
			resources, resourceErr := svr.lifecycleResources()
			if resourceErr == nil {
				resourceErr = svr.validateConnectionGraphForCleanup(resources, connectionID)
			}
			if resourceErr == nil {
				key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
				resourceErr = resources.Delete(cleanupCtx, key)
				if resourceErr == nil {
					resourceErr = svr.finishConnectionGraphRemoval(connectionID)
				}
			}
			err = errors.Join(err, resourceErr)
		}
	}()

	ips := svr.getSudoTunIPs(ctx)
	tunV4, tunV6 := resolveTunIP(options, ips)
	if tunV4 == "" {
		return fmt.Errorf("no TUN IP found for connection %s: %w", connectionID, config.ErrTunDeviceFailed)
	}
	pc, ok := options.(handler.ProxyController)
	if !ok {
		return fmt.Errorf("proxy injection not available for connection %s: %w", connectionID, config.ErrConnectionNotFound)
	}
	var podList []v1.Pod
	podList, err = pc.GetRunningPodList(cancel)
	if err != nil {
		return err
	}
	image := podList[0].Spec.Containers[0].Image
	resources, resourceErr := svr.lifecycleResources()
	if resourceErr != nil {
		return resourceErr
	}
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: connectionID}
	record := resources.Snapshot().Resources[proxyKey]
	if record == nil || record.Phase == lifecycle.PhaseRemoved {
		return fmt.Errorf("proxy attachment %s: %w", connectionID, config.ErrConnectionNotFound)
	}
	operation := &proxyAdmissionOperation{
		controller: pc, namespace: req.Namespace, workloads: workloads, headers: req.Headers, portMap: req.PortMap,
		image: image, tunV4: tunV4, tunV6: tunV6,
	}
	_, err = resources.Ensure(withProxyAdmissionOperation(plog.WithLogger(cancel, logger), operation), *record)
	if err != nil {
		plog.G(ctx).Errorf("Failed to inject inbound sidecar: %v", err)
		return err
	}
	return nil
}

func convert(req *rpc.ProxyRequest) *rpc.ConnectRequest {
	return &rpc.ConnectRequest{
		KubeconfigBytes:      req.KubeconfigBytes,
		Namespace:            req.Namespace,
		ExtraRoute:           req.ExtraRoute,
		SshJump:              req.SshJump,
		TransferImage:        req.TransferImage,
		Image:                req.Image,
		ImagePullSecretName:  req.ImagePullSecretName,
		Foreground:           req.Foreground,
		Level:                req.Level,
		OriginKubeconfigPath: req.OriginKubeconfigPath,
		ManagerNamespace:     req.ManagerNamespace,
	}
}
