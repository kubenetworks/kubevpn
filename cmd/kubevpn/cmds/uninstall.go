package cmds

import (
	"context"
	"os"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/ptr"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	pkgssh "github.com/wencaiwulue/kubevpn/v2/pkg/ssh"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// resolveUninstallNamespace keeps namespace selection on --namespace. The optional
// positional manager name is accepted for compatibility but never overrides it.
func resolveUninstallNamespace(namespace string, _ []string) string {
	return namespace
}

func CmdUninstall(f cmdutil.Factory) *cobra.Command {
	var sshConf = &pkgssh.SshConfig{}
	cmd := &cobra.Command{
		Use:   "uninstall [MANAGER_NAME]",
		Args:  cobra.MaximumNArgs(1),
		Short: "Uninstall all resource create by kubevpn in k8s cluster",
		Long: templates.LongDesc(i18n.T(`
		Uninstall all resource create by kubevpn in k8s cluster
		
		Uninstall will delete all resources create by kubevpn in k8s cluster, like deployment, service, serviceAccount...
		and it will also delete local develop docker containers, docker networks. delete hosts entry added by kubevpn,
		cleanup DNS settings.
		`)),
		Example: templates.Examples(i18n.T(`
        # Uninstall default namespace
		  kubevpn uninstall

		# Uninstall another namespace test
		  kubevpn uninstall -n test

		# Uninstall cluster api-server behind of bastion host or ssh jump host
		kubevpn uninstall --ssh-addr 192.168.1.100:22 --ssh-username root --ssh-keyfile ~/.ssh/ssh.pem

		# It also supports ProxyJump, like
		┌──────┐     ┌──────┐     ┌──────┐     ┌──────┐                 ┌────────────┐
		│  pc  ├────►│ ssh1 ├────►│ ssh2 ├────►│ ssh3 ├─────►... ─────► │ api-server │
		└──────┘     └──────┘     └──────┘     └──────┘                 └────────────┘
		kubevpn uninstall --ssh-alias <alias>

		# Support ssh auth GSSAPI
        kubevpn uninstall --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-keytab /path/to/keytab
        kubevpn uninstall --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-cache /path/to/cache
        kubevpn uninstall --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-password <PASSWORD>
		`)),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			cmd.SetContext(plog.WithLogger(cmd.Context(), plog.NewClientLogger()))
			return daemon.StartupDaemon(cmd.Context())
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			bytes, ns, err := util.ConvertToKubeConfigBytes(f)
			if err != nil {
				return err
			}
			ns = resolveUninstallNamespace(ns, args)
			cli, err := daemon.GetClient(false)
			if err != nil {
				return err
			}
			_, disconnectErr := runRPCStream[rpc.DisconnectRequest, rpc.DisconnectResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
				return cli.Disconnect(ctx)
			}, &rpc.DisconnectRequest{
				KubeconfigBytes: ptr.To(string(bytes)),
				Namespace:       ptr.To(ns),
				SshJump:         handler.SshConfigToRPC(sshConf),
				Level:           plog.GetLogLevel(),
			}, os.Stdout)
			if disconnectErr != nil {
				plog.G(cmd.Context()).Warnf("Failed to disconnect from cluster: %v", disconnectErr)
			}

			req := &rpc.UninstallRequest{
				KubeconfigBytes: string(bytes),
				Namespace:       ns,
				SshJump:         handler.SshConfigToRPC(sshConf),
				Level:           plog.GetLogLevel(),
			}
			_, err = runRPCStream[rpc.UninstallRequest, rpc.UninstallResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
				return cli.Uninstall(ctx)
			}, req, os.Stdout)
			if err != nil {
				return err
			}
			return nil
		},
	}

	pkgssh.AddSshFlags(cmd.Flags(), sshConf)
	handler.AddDebugFlag(cmd.Flags())
	return cmd
}
