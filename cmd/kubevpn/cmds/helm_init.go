package cmds

import (
	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
)

func CmdHelmInit(factory cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "helm-init",
		Args:  cobra.NoArgs,
		Short: i18n.T("Initialize TLS and restart the deployment for Helm installation"),
		Long:  templates.LongDesc(i18n.T(`Initialize TLS and restart the deployment for Helm installation.`)),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			return handler.Once(cmd.Context(), factory)
		},
		Hidden:                true,
		DisableFlagsInUseLine: true,
	}
	cmd.Flags().StringVar(&config.Image, "image", config.Image, "use this image to startup container")
	return cmd
}
