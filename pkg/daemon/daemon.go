package daemon

import (
	"context"
	"errors"
	"fmt"
	golog "log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"gopkg.in/natefinch/lumberjack.v2"
	glog "gvisor.dev/gvisor/pkg/log"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/action"
	_ "github.com/wencaiwulue/kubevpn/v2/pkg/daemon/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// SvrOption holds the runtime state for a daemon server instance, including its gRPC server and lifecycle controls.
type SvrOption struct {
	ctx    context.Context
	cancel context.CancelFunc

	uptime int64
	svr    *action.Server

	IsSudo bool
	ID     string
}

// Start initializes logging, creates the Unix socket listener, and serves the gRPC daemon until the context is cancelled.
func (o *SvrOption) Start(ctx context.Context) error {
	instanceLock, err := acquireDaemonInstanceLock(o.IsSudo)
	if err != nil {
		return err
	}
	defer instanceLock.Close()

	sockPath := config.GetSockPath(o.IsSudo)
	if err = rejectActiveDaemonSocket(ctx, o.IsSudo); err != nil {
		return err
	}
	if err = os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	o.ctx, o.cancel = context.WithCancel(ctx)
	l, rotationDone := initLogging(o.ctx, o.IsSudo)
	var closeLoggingOnce sync.Once
	closeLogging := func() {
		closeLoggingOnce.Do(func() {
			o.cancel()
			<-rotationDone
			_ = l.Close()
		})
	}
	defer closeLogging()

	var lc net.ListenConfig
	lis, err := lc.Listen(o.ctx, "unix", sockPath)
	if err != nil {
		return err
	}
	defer lis.Close()
	lis.(*net.UnixListener).SetUnlinkOnClose(false)
	go o.detectUnixSocksFile(o.ctx)

	err = os.Chmod(sockPath, config.FileModeSocket)
	if err != nil {
		return err
	}

	err = writePIDToFile(o.IsSudo)
	if err != nil {
		return err
	}

	// Panic handler runs outermost (turning panics into codes.Internal); the classify
	// interceptor then maps remaining handler errors to gRPC status codes for exit-code
	// derivation, leaving already-coded errors (incl. codes.Internal) untouched.
	svr := grpc.NewServer(
		grpc.ChainUnaryInterceptor(rpc.UnaryPanicHandler, rpc.UnaryClassifyInterceptor),
		grpc.ChainStreamInterceptor(rpc.StreamPanicHandler, rpc.StreamClassifyInterceptor),
	)
	adminCleanup, err := admin.Register(svr)
	if err != nil {
		plog.G(ctx).Errorf("Failed to register admin: %v", err)
		return err
	}
	grpc_health_v1.RegisterHealthServer(svr, health.NewServer())
	defer adminCleanup()
	reflection.Register(svr)
	// [tun-client] 198.18.0.101 - 127.0.0.1:8422: dial tcp 127.0.0.1:55407: connect: can't assign requested address
	http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 100
	// startup a http server
	// With downgrading-capable gRPC server, which can also handle HTTP.
	downgradingServer := &http.Server{}
	defer downgradingServer.Close()
	var h2Server http2.Server
	err = http2.ConfigureServer(downgradingServer, &h2Server)
	if err != nil {
		plog.G(ctx).Errorf("Failed to configure http2: %v", err)
		return err
	}
	handler := createDowngradingHandler(svr, http.HandlerFunc(http.DefaultServeMux.ServeHTTP))
	downgradingServer.Handler = h2c.NewHandler(handler, &h2Server)
	o.uptime = time.Now().Unix()
	// Cancel is invoked by Quit after resource cleanup. It must only shut down
	// the server: calling Quit here would re-enter beginQuit while the outer Quit
	// still holds the daemon admission write lock, deadlocking before Close.
	cleanup := func() {
		o.svr.Cancel = nil
		_ = downgradingServer.Close()
		closeLogging()
	}
	o.svr = &action.Server{Cancel: cleanup, IsSudo: o.IsSudo, GetClient: GetClient, InvalidateClient: InvalidateClient, LogFile: l, ID: o.ID}
	if !o.IsSudo {
		go o.svr.RestoreAndReconcile(o.ctx)
		// Continuously track root-daemon liveness so `kubevpn status` reflects a crashed
		// root daemon within ~one probe interval instead of waiting on the 90s heartbeat.
		go o.svr.MonitorSudoLiveness(o.ctx)
	}
	rpc.RegisterDaemonServer(svr, o.svr)
	return downgradingServer.Serve(lis)
}

// Stop cancels the server context and runs the same resource cleanup as a Quit
// RPC. Quit invokes Cancel to close the server; a non-nil Cancel also makes Stop
// idempotent after an RPC-initiated shutdown.
func (o *SvrOption) Stop() {
	if o.cancel != nil {
		o.cancel()
	}
	if o.svr != nil && o.svr.Cancel != nil {
		_ = o.svr.Quit(nil)
	}
}

// rejectActiveDaemonSocket protects an older daemon that predates instance
// locks. Only connection failure plus a dead PID proves a socket is stale;
// timeouts and ambiguous errors always preserve the existing endpoint.
func rejectActiveDaemonSocket(ctx context.Context, isSudo bool) error {
	sockPath := config.GetSockPath(isSudo)
	if _, err := os.Stat(sockPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, config.DaemonProbeTimeout)
	defer cancel()
	_, conn, err := getClientWithoutCache(probeCtx, isSudo)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		return fmt.Errorf("%w: socket %s is active", errDaemonAlreadyRunning, sockPath)
	}
	staleTransport := status.Code(err) == codes.Unavailable || errors.Is(err, os.ErrNotExist)
	if staleTransport && !pidFileProcessAlive(config.GetPidPath(isSudo)) {
		return nil
	}
	return fmt.Errorf("cannot verify daemon socket %s is stale: %w", sockPath, err)
}

// createDowngradingHandler takes a gRPC server and a plain HTTP handler, and returns an HTTP handler that has the
// capability of handling HTTP requests and gRPC requests that may require downgrading the response to gRPC-Web or gRPC-WebSocket.
//
//	if r.ProtoMajor == 2 && strings.HasPrefix(
//		r.Header.Get("Content-Type"), "application/grpc") {
//		grpcServer.ServeHTTP(w, r)
//	} else {
//		yourMux.ServeHTTP(w, r)
//	}
func createDowngradingHandler(grpcServer *grpc.Server, httpHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
		} else {
			httpHandler.ServeHTTP(w, r)
		}
	})
}

func (o *SvrOption) detectUnixSocksFile(ctx context.Context) {
	var f = func() {
		_, err := os.Stat(config.GetSockPath(o.IsSudo))
		if errors.Is(err, os.ErrNotExist) {
			o.Stop()
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, config.DaemonProbeTimeout)
		defer cancel()
		client, conn, err := getClientWithoutCache(probeCtx, o.IsSudo)
		if conn != nil {
			defer conn.Close()
		}
		if err != nil {
			return
		}

		var identify *rpc.IdentifyResponse
		identify, err = client.Identify(probeCtx, &rpc.IdentifyRequest{})
		if err != nil {
			return
		}
		if identify.ID != o.ID {
			o.Stop()
			return
		}
	}
	go func() {
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			return
		}
		defer watcher.Close()
		err = watcher.Add(config.GetPidPath(o.IsSudo))
		if err != nil {
			return
		}
		for {
			select {
			case <-watcher.Events:
				f()
			case <-ctx.Done():
				return
			case <-watcher.Errors:
				return
			}
		}
	}()

	const pollInterval = 2 * time.Second
	wait.UntilWithContext(ctx, func(context.Context) { f() }, pollInterval)
}

func writePIDToFile(isSudo bool) error {
	pidPath := config.GetPidPath(isSudo)
	pid := os.Getpid()
	return os.WriteFile(pidPath, []byte(strconv.Itoa(pid)), config.FileModeFile)
}

// initLogging creates a rotating log file and wires all loggers (logrus, klog, gvisor, plog)
// to write to it. The returned channel closes after the rotation goroutine exits.
func initLogging(ctx context.Context, isSudo bool) (*lumberjack.Logger, <-chan struct{}) {
	l := &lumberjack.Logger{
		Filename:   config.GetDaemonLogPath(isSudo),
		MaxSize:    100,
		MaxAge:     3,
		MaxBackups: 3,
		LocalTime:  true,
		Compress:   false,
	}

	log.SetOutput(l)
	golog.Default().SetOutput(l)
	klog.SetOutput(l)
	klog.LogToStderr(false)
	plog.L.SetOutput(l)
	plog.L.SetLevel(log.DebugLevel)
	glog.SetTarget(plog.ServerEmitter{Writer: &glog.Writer{Next: l}})
	rest.SetDefaultWarningHandler(rest.NoWarnings{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		rotateLog(ctx, l)
	}()
	return l, done
}

// rotateLog rotates the log file daily at midnight and exits with the daemon.
func rotateLog(ctx context.Context, l *lumberjack.Logger) {
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.Local)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := l.Rotate(); err != nil {
				// The file sink itself may be broken. Stderr reaches the detached
				// daemon's startup log instead of disappearing into that same sink.
				_, _ = fmt.Fprintf(os.Stderr, "kubevpn: failed to rotate daemon log %s: %v\n", l.Filename, err)
			}
		}
	}
}
