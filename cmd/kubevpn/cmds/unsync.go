package cmds

import (
	"context"
	"os"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	utilcomp "k8s.io/kubectl/pkg/util/completion"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

func CmdUnsync(f cmdutil.Factory) *cobra.Command {
	var cmd = &cobra.Command{
		Use:   "unsync TYPE/NAME...",
		Args:  cobra.MatchAll(cobra.OnlyValidArgs, cobra.MinimumNArgs(1)),
		Short: "Unsync target resource",
		Long: templates.LongDesc(i18n.T(`
		Remove sync resource

		This command is design to remove sync resources, after use command 'kubevpn sync xxx', 
		it will generate and create a new resource in target k8s cluster with format [resource_name]_sync_xxxxx,
		use this command to remove this created resources.
		`)),
		Example: templates.Examples(i18n.T(`
        # leave proxy resources to origin
        kubevpn unsync deployment/authors-sync-645d7
		`)),
		PreRunE: func(cmd *cobra.Command, args []string) (err error) {
			return daemon.StartupDaemon(cmd.Context())
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := daemon.GetClient(false)
			if err != nil {
				return err
			}
			req := &rpc.UnsyncRequest{
				Workloads: args,
				Level:     plog.GetLogLevel(),
			}
			resp, err := cli.Unsync(context.Background())
			if err != nil {
				return err
			}
			err = resp.Send(req)
			if err != nil {
				return err
			}
			_, err = printProgressStream[rpc.UnsyncResponse](cmd.Context(), resp, os.Stdout)
			if err != nil {
				if status.Code(err) == codes.Canceled {
					return nil
				}
				return err
			}
			return nil
		},
	}
	handler.AddDebugFlag(cmd.Flags())
	cmd.ValidArgsFunction = utilcomp.ResourceTypeAndNameCompletionFunc(f)
	return cmd
}
