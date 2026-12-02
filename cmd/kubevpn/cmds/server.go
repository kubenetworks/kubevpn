package cmds

import (
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"time"

	"github.com/docker/docker/libnetwork/resolvconf"
	miekgdns "github.com/miekg/dns"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"go.uber.org/automaxprocs/maxprocs"
	glog "gvisor.dev/gvisor/pkg/log"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/trafficmanager"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

func CmdServer(f cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "server",
		Hidden: true,
		Args:   cobra.NoArgs,
		Short:  "Run the unified traffic manager",
		Long: templates.LongDesc(i18n.T(`
			Run the traffic manager VPN, xDS/DHCP, and DNS components in one process.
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
			conf, err := miekgdns.ClientConfigFromFile(resolvconf.Path())
			if err != nil {
				return fmt.Errorf("read dns upstream config: %w", err)
			}
			return trafficmanager.Run(plog.WithLogger(ctx, logger), trafficmanager.Options{
				Factory: f, Logger: logger, DNSConfig: conf,
			})
		},
	}
	cmd.Flags().BoolVar(&config.Debug, "debug", false, "Enable debug log or not")
	return cmd
}
