package cmds

import (
	"bytes"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/printers"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

func CmdConnection(f cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "connection",
		Short:   "Connection management",
		Aliases: []string{"conn"},
	}
	cmd.AddCommand(cmdConnectionList(f))
	cmd.AddCommand(cmdConnectionUse(f))
	return cmd
}

func cmdConnectionList(f cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Short:   i18n.T("List all connections"),
		Aliases: []string{"ls"},
		Long:    templates.LongDesc(i18n.T(`List all connections connected to cluster network`)),
		Example: templates.Examples(i18n.T(`
		# list all connections
		kubevpn connection ls
		# list connections by alias conn
		kubevpn conn ls
		`)),
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := queryReadOnlyConnectionList(cmd)
			if err != nil {
				return err
			}
			var sb = new(bytes.Buffer)
			w := printers.GetNewTabWriter(sb)
			genConnectMsg(w, resp.CurrentConnectionID, resp.List)
			_ = w.Flush()
			_, _ = fmt.Fprint(cmd.OutOrStdout(), sb.String())
			return nil
		},
	}
	return cmd
}

func queryReadOnlyConnectionList(cmd *cobra.Command) (*rpc.ConnectionListResponse, error) {
	cli, err := readOnlyDaemonClient(false)
	if err != nil {
		if !isReadOnlyOfflineAcquisition(err) {
			return nil, err
		}
	} else {
		resp, rpcErr := cli.ConnectionList(cmd.Context(), &rpc.ConnectionListRequest{})
		if rpcErr != nil {
			return nil, rpcErr
		}
		return resp, nil
	}
	offline, err := readOnlyStatusResponse(nil)
	if err != nil {
		return nil, err
	}
	return &rpc.ConnectionListResponse{List: offline.List, CurrentConnectionID: offline.CurrentConnectionID}, nil
}

func cmdConnectionUse(f cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "use",
		Short: i18n.T("Use a specific connection"),
		Long: templates.LongDesc(i18n.T(`
		Use a specific connection.
		`)),
		Example: templates.Examples(i18n.T(`
		# use a specific connection, change current connection to special id, cmd sync/unsync will use this connection
		kubevpn connection use 03dc50feb8c3
		`)),
		PreRunE: func(cmd *cobra.Command, args []string) (err error) {
			// startup daemon process and sudo process
			return daemon.StartupDaemon(cmd.Context())
		},
		Args: cobra.MatchAll(cobra.OnlyValidArgs, cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := &rpc.ConnectionUseRequest{
				ConnectionID: args[0],
			}
			cli, err := daemon.GetClient(false)
			if err != nil {
				return err
			}
			_, err = cli.ConnectionUse(cmd.Context(), req)
			if err != nil {
				return err
			}
			return nil
		},
	}
	return cmd
}
