package trafficmanager

import (
	"context"
	"fmt"
	"time"

	miekgdns "github.com/miekg/dns"
	log "github.com/sirupsen/logrus"
	"k8s.io/client-go/kubernetes"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/endpoint"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/xds"
)

type Options struct {
	Factory         cmdutil.Factory
	Clientset       kubernetes.Interface
	Namespace       string
	Logger          *log.Logger
	VPNListeners    []string
	XDSPort         uint
	DNSNetwork      string
	DNSAddress      string
	DNSConfig       *miekgdns.ClientConfig
	ShutdownTimeout time.Duration
}

func Run(ctx context.Context, opts Options) error {
	if opts.Logger == nil {
		opts.Logger = plog.L
	}
	if len(opts.VPNListeners) == 0 {
		opts.VPNListeners = []string{
			fmt.Sprintf("gtcp://:%d", config.PortTCP),
			fmt.Sprintf("gudp://:%d", config.PortUDP),
		}
	}
	if opts.XDSPort == 0 {
		opts.XDSPort = config.PortXDS
	}
	if opts.DNSNetwork == "" {
		opts.DNSNetwork = "udp"
	}
	if opts.DNSAddress == "" {
		opts.DNSAddress = fmt.Sprintf(":%d", config.PortDNS)
	}
	if opts.DNSConfig == nil {
		return fmt.Errorf("dns upstream config is required")
	}
	if opts.Clientset == nil {
		if opts.Factory == nil {
			return fmt.Errorf("kubernetes factory is required")
		}
		restConfig, err := opts.Factory.ToRESTConfig()
		if err != nil {
			return fmt.Errorf("load kubernetes rest config: %w", err)
		}
		opts.Clientset, err = kubernetes.NewForConfig(restConfig)
		if err != nil {
			return fmt.Errorf("create kubernetes client: %w", err)
		}
	}
	if opts.Namespace == "" {
		if opts.Factory == nil {
			return fmt.Errorf("kubernetes factory is required")
		}
		namespace, err := util.GetNamespace(opts.Factory)
		if err != nil {
			return fmt.Errorf("resolve manager namespace: %w", err)
		}
		opts.Namespace = namespace
	}
	hub := endpoint.NewRouteHub()
	hub.RequireRouteAuthorization()
	servers, err := endpoint.GenerateServers(opts.VPNListeners, hub)
	if err != nil {
		return fmt.Errorf("create vpn listeners: %w", err)
	}
	dnsConn, err := dns.Listen(opts.DNSNetwork, opts.DNSAddress)
	if err != nil {
		for _, server := range servers {
			_ = server.Listener.Close()
		}
		return fmt.Errorf("listen dns: %w", err)
	}
	h := newHealth(nil)
	h.Ready(VPN)
	h.Ready(DNS)
	baseCtx := plog.WithLogger(ctx, opts.Logger)
	return supervise(baseCtx, plog.G(baseCtx), []componentRunner{
		{name: VPN, run: func(runCtx context.Context) error {
			return handler.Run(plog.WithField(runCtx, "component", string(VPN)), servers)
		}},
		{name: XDS, run: func(runCtx context.Context) error {
			xdsCtx := plog.WithField(runCtx, "component", string(XDS))
			return xds.Run(xdsCtx, xds.RunOptions{
				Factory: opts.Factory, Clientset: opts.Clientset, Namespace: opts.Namespace, Router: hub,
				Port: opts.XDSPort, Logger: plog.G(xdsCtx), Health: h.Server(),
				Ready: func() { h.Ready(XDS) },
			})
		}},
		{name: DNS, run: func(runCtx context.Context) error {
			return dns.Serve(runCtx, dnsConn, opts.DNSConfig,
				plog.G(plog.WithField(runCtx, "component", string(DNS))))
		}},
	}, h, opts.ShutdownTimeout)
}
