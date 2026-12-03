package cmds

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

// CmdSSHStart starts the remote SSH data-plane session through the sudo daemon.
// Set the local TUN IP with a /32 mask because SSH uses 198.18.0.0/16.
func CmdSSHStart(cmdutil.Factory) *cobra.Command {
	var clientIP string
	cmd := &cobra.Command{
		Use:    "ssh-start",
		Args:   cobra.NoArgs,
		Hidden: true,
		Short:  "Start an SSH data-plane session",
		Long:   templates.LongDesc(i18n.T(`Start an SSH data-plane session through the sudo daemon.`)),
		Example: templates.Examples(i18n.T(`
        # Start an SSH data-plane session
        kubevpn ssh-start --client-ip 198.18.0.123/32
		`)),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			err := daemon.StartupDaemon(cmd.Context())
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := daemon.GetClient(true)
			if err != nil {
				return err
			}
			resp, err := cli.SshStart(cmd.Context(), &rpc.SshStartRequest{ClientIP: clientIP})
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(os.Stdout, resp.ServerIP)
			return err
		},
	}
	cmd.Flags().StringVar(&clientIP, "client-ip", "", "Client cidr")
	return cmd
}
