package action

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/grpc"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// Sync handles the bidirectional file sync RPC, connecting to the cluster and synchronizing local directories with remote workloads.
func (svr *Server) Sync(resp rpc.Daemon_SyncServer) (err error) {
	req, err := resp.Recv()
	if err != nil {
		return err
	}
	logger := newServerStreamLogger(svr.LogFile, req.Level, func(msg string) error {
		return resp.Send(&rpc.SyncResponse{Message: msg})
	})

	connReq := &rpc.ConnectRequest{
		KubeconfigBytes:      req.KubeconfigBytes,
		Namespace:            req.Namespace,
		ExtraRoute:           req.ExtraRoute,
		SshJump:              req.SshJump,
		TransferImage:        req.TransferImage,
		Image:                req.Image,
		ImagePullSecretName:  req.ImagePullSecretName,
		Level:                req.Level,
		OriginKubeconfigPath: req.OriginKubeconfigPath,
	}
	cli, err := svr.GetClient(false)
	if err != nil {
		return err
	}

	var connResp grpc.BidiStreamingClient[rpc.ConnectRequest, rpc.ConnectResponse]
	var connRespMu sync.Mutex
	session := NewSessionLifecycle(logger)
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
		session.Cancel()
	}()

	cr, connErr := cli.Connect(context.Background())
	if connErr != nil {
		return connErr
	}
	connRespMu.Lock()
	connResp = cr
	connRespMu.Unlock()
	err = connResp.Send(connReq)
	if err != nil {
		return err
	}
	var connectionID string
	err = grpcutil.CopyAndConvertGRPCStream[rpc.ConnectResponse, rpc.SyncResponse](
		connResp,
		resp,
		func(r *rpc.ConnectResponse) *rpc.SyncResponse {
			if r.ConnectionID != "" {
				connectionID = r.ConnectionID
			}
			// Forward the message (with any step sentinel) to the CLI for spinner
			// rendering, but strip the sentinel from the log-file copy.
			_, fileMsg := plog.DecodeStep(r.Message)
			_, _ = svr.LogFile.Write([]byte(fileMsg))
			return &rpc.SyncResponse{Message: r.Message}
		})
	if err != nil {
		return err
	}
	if connectionID == "" {
		return fmt.Errorf("cluster connection ID is empty: %w", config.ErrConnectionNotFound)
	}
	return svr.syncWorkloads(session, req, connectionID)
}
