package cmds

import (
	"context"
	"os"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

func CmdLeave(f cmdutil.Factory) *cobra.Command {
	var leaveCmd = &cobra.Command{
		Use:   "leave",
		Short: i18n.T("Leave proxied resources"),
		Long: templates.LongDesc(i18n.T(`
			Remove only the current connection OwnerID rules from the selected workloads.
			Other users' rules are preserved. Leave never modifies workload PodTemplates or containers.
			`)),
		Example: templates.Examples(i18n.T(`
		# leave proxy resource and restore it to origin
		kubevpn leave deployment/authors
		`)),
		Args: cobra.MatchAll(cobra.OnlyValidArgs, cobra.MinimumNArgs(1)),
		PreRunE: func(cmd *cobra.Command, args []string) (err error) {
			return daemon.StartupDaemon(cmd.Context())
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			_, ns, err := util.ConvertToKubeConfigBytes(f)
			if err != nil {
				return err
			}
			cli, err := daemon.GetClient(false)
			if err != nil {
				return err
			}
			req := &rpc.LeaveRequest{
				Namespace: ns,
				Workloads: args,
				Level:     plog.GetLogLevel(),
			}
			_, err = runRPCStream[rpc.LeaveRequest, rpc.LeaveResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
				return cli.Leave(ctx)
			}, req, os.Stdout)
			if err != nil {
				return err
			}
			return nil
		},
	}
	handler.AddDebugFlag(leaveCmd.Flags())
	return leaveCmd
}
