package xds

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/health"
	"k8s.io/client-go/kubernetes"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// applyDebugLevel raises the logger to DebugLevel when --debug is set. The
// xds command binds --debug to config.Debug, and the sidecar is
// deployed with --debug, so its xds container logs at Debug by
// default (see pkg/handler/traffmgr_resources.go).
func applyDebugLevel(logger *log.Entry) {
	if config.Debug {
		logger.Logger.SetLevel(log.DebugLevel)
	}
}

type WatchFunc func(context.Context, chan<- NotifyMessage, ...OnDHCPChange) error

type RunOptions struct {
	Factory   cmdutil.Factory
	Clientset kubernetes.Interface
	Namespace string
	Port      uint
	Logger    *log.Entry
	Health    *health.Server
	Ready     func()
	Watch     WatchFunc
}

// Main starts the envoy xDS control plane using a kubectl factory.
func Main(ctx context.Context, factory cmdutil.Factory, port uint, logger *log.Entry) error {
	namespace, err := util.GetNamespace(factory)
	if err != nil {
		return err
	}
	restConfig, err := factory.ToRESTConfig()
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	return Run(ctx, RunOptions{
		Factory: factory, Clientset: clientset, Namespace: namespace, Port: port, Logger: logger,
		Watch: func(ctx context.Context, ch chan<- NotifyMessage, callbacks ...OnDHCPChange) error {
			return Watch(ctx, factory, ch, callbacks...)
		},
	})
}

// Run starts the envoy xDS control plane with injectable Kubernetes dependencies.
func Run(ctx context.Context, opts RunOptions) error {
	if opts.Logger == nil {
		opts.Logger = plog.G(ctx)
	}
	if opts.Clientset == nil {
		return fmt.Errorf("xds clientset is required")
	}
	if opts.Namespace == "" {
		return fmt.Errorf("xds namespace is required")
	}
	if opts.Watch == nil {
		opts.Watch = func(ctx context.Context, ch chan<- NotifyMessage, callbacks ...OnDHCPChange) error {
			return WatchClient(ctx, opts.Clientset, opts.Namespace, ch, callbacks...)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	applyDebugLevel(opts.Logger)
	snapshotCache := cache.NewSnapshotCache(false, cache.IDHash{}, opts.Logger)
	proc := newProcessor(snapshotCache, opts.Logger)

	var factories []cmdutil.Factory
	if opts.Factory != nil {
		factories = append(factories, opts.Factory)
	}
	// TunConfigServer is a hard prerequisite for the data plane. Its init retries
	// transient API blips internally; a returned error is fatal so the process
	// exits non-zero and K8s restarts it, rather than serving an xDS endpoint that
	// silently lacks TunConfigService (which would fail every client's TUN setup
	// with "unknown service rpc.TunConfigService" for the pod's whole lifetime).
	tunConfig, err := NewTunConfigServer(ctx, opts.Clientset, opts.Namespace, factories...)
	if err != nil {
		return fmt.Errorf("start TunConfigServer: %w", err)
	}
	defer func() { cancel(); workers.Wait(); tunConfig.Close() }()
	tunConfig.StartLeaseReaper(ctx)
	// Warm the cluster CIDR + DNS caches in-cluster BEFORE serving, so both are
	// populated before the first client connects (no first-connect fallback race).
	// Both are cheap now — no probe pod / no exec (see docs/46), just a few API calls
	// and a local file read. Each is bounded so a stuck API call cannot hang xds
	// startup; warm-up is best-effort and degrade-safe (a miss → client falls back).
	warmup := func(fn func(context.Context), timeout time.Duration) {
		warmCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		fn(warmCtx)
	}
	warmup(tunConfig.WarmClusterCIDRCache, 10*time.Second)
	warmup(tunConfig.WarmClusterDNSCache, 5*time.Second)

	errChan := make(chan error, 2)

	// Publish node-boundary attachments when available.
	if tunConfig.attachmentPublisher != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			plog.G(ctx).Infof("[AttachmentPublisher] starting")
			if err := tunConfig.attachmentPublisher.Start(ctx); err != nil && err != ctx.Err() {
				plog.G(ctx).Warnf("[AttachmentPublisher] stopped: %v", err)
			}
		}()
	} else {
		plog.G(ctx).Infof("[AttachmentPublisher] disabled")
	}

	workers.Add(1)
	go func() {
		defer workers.Done()
		server := serverv3.NewServer(ctx, snapshotCache, nil)
		errChan <- runServer(ctx, server, tunConfig, opts.Port, opts.Health, opts.Ready)
	}()

	notifyCh := make(chan NotifyMessage, 100)

	notifyCh <- NotifyMessage{}
	workers.Add(1)
	go func() {
		defer workers.Done()
		errChan <- opts.Watch(ctx, notifyCh, tunConfig.ReconcileDHCP, tunConfig.ReconcileAllocsFromConfigMap)
	}()

	for {
		select {
		case msg := <-notifyCh:
			err := proc.ProcessFile(msg)
			if err != nil {
				plog.G(ctx).Errorf("Failed to process file: %v", err)
				return err
			}
		case err := <-errChan:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
