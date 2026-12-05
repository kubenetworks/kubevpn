package cmds

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/logfile"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

func CmdLogs(f cmdutil.Factory) *cobra.Command {
	req := &rpc.LogRequest{}
	cmd := &cobra.Command{
		Use:   "logs",
		Args:  cobra.NoArgs,
		Short: i18n.T("Log kubevpn daemon grpc server"),
		Long: templates.LongDesc(i18n.T(`
		Print the logs for kubevpn daemon grpc server. it will show sudo daemon and daemon grpc server log in both
		`)),
		Example: templates.Examples(i18n.T(`
        # show log for kubevpn daemon server
        kubevpn logs
        # follow more log
        kubevpn logs -f
        # only show logs for a specific connection
        kubevpn logs --connection-id 7689bab91b63
        # only show logs for a specific tun device
        kubevpn logs --tun utun5
		`)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return logfile.Stream(cmd.Context(), logfile.Options{
				Follow:       req.Follow,
				Lines:        req.Lines,
				ConnectionID: req.ConnectionID,
				Tun:          req.Tun,
				UserPath:     config.GetDaemonLogPath(false),
				RootPath:     config.GetDaemonLogPath(true),
			}, func(message string) error {
				_, err := fmt.Fprint(os.Stdout, message)
				return err
			})
		},
	}
	cmd.Flags().BoolVarP(&req.Follow, "follow", "f", false, "Specify if the logs should be streamed.")
	cmd.Flags().Int32VarP(&req.Lines, "lines", "l", 10, "Lines of recent log file to display.")
	cmd.Flags().StringVar(&req.ConnectionID, "connection-id", "", "Only show logs tagged with this connection id (untagged/shared lines are kept).")
	cmd.Flags().StringVar(&req.Tun, "tun", "", "Only show logs tagged with this TUN device name, e.g. utun5 (untagged/shared lines are kept).")
	return cmd
}
