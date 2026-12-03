package action

import (
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/logfile"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

// Logs handles the Logs RPC, streaming the daemon's log output (both user and root) with optional follow mode.
func (svr *Server) Logs(resp rpc.Daemon_LogsServer) error {
	req, err := resp.Recv()
	if err != nil {
		return err
	}
	return logfile.Stream(resp.Context(), logfile.Options{
		Follow:       req.Follow,
		Lines:        req.Lines,
		ConnectionID: req.ConnectionID,
		Tun:          req.Tun,
		UserPath:     config.GetDaemonLogPath(false),
		RootPath:     config.GetDaemonLogPath(true),
	}, func(message string) error {
		return resp.Send(&rpc.LogResponse{Message: message})
	})
}
