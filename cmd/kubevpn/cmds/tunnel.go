package cmds

import (
	"math/rand"
	"os"
	"runtime"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"go.uber.org/automaxprocs/maxprocs"
	glog "gvisor.dev/gvisor/pkg/log"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/endpoint"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

func CmdTunnel(cmdutil.Factory) *cobra.Command {
	var listeners []string
	cmd := &cobra.Command{
		Use:    "tunnel",
		Args:   cobra.NoArgs,
		Hidden: true,
		Short:  "Run protocol listeners and tunnel forwarding",
		Long: templates.LongDesc(i18n.T(`
		Run protocol listeners and tunnel forwarding for node agents and standalone tunnels.
		`)),
		Example: templates.Examples(i18n.T(`
        # tunnel listener
        kubevpn tunnel -l "gtcp://:10801" -l "tun://?net=198.18.0.123/32"
		`)),
		PreRun: func(*cobra.Command, []string) {
			runtime.GOMAXPROCS(0)
			go util.StartupPProfForServer(config.PProfPort)
			glog.SetTarget(plog.ServerEmitter{Writer: &glog.Writer{Next: os.Stderr}})
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			rand.Seed(time.Now().UnixNano())
			_, _ = maxprocs.Set(maxprocs.Logger(nil))
			ctx := cmd.Context()
			logger := plog.InitLoggerForServer()
			logger.SetLevel(util.If(config.Debug, log.DebugLevel, log.InfoLevel))
			servers, err := endpoint.GenerateServers(listeners, endpoint.NewRouteHub())
			if err != nil {
				plog.G(ctx).Errorf("Parse server failed: %v", err)
				return err
			}
			return handler.Run(plog.WithLogger(ctx, logger), servers)
		},
	}
	cmd.Flags().StringArrayVarP(&listeners, "listener", "l", []string{}, "Startup listener server. eg: tcp://localhost:1080")
	cmd.Flags().BoolVar(&config.Debug, "debug", false, "Enable debug log or not")
	return cmd
}
