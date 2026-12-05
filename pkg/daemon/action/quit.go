package action

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// SetCancel installs the daemon's shutdown callback and returns the previous
// callback so the caller can compose shutdown operations. The callback is
// guarded by daemonGate and consumed at most once.
func (svr *Server) SetCancel(cancel func()) (previous func()) {
	return svr.daemonGate.setCancel(cancel)
}

// Quit handles the Quit RPC, attempting every connection cleanup before stopping
// the daemon. Failed user graphs remain CleanupPending for the next startup.
// Concurrent and repeated calls wait for the first cleanup and return its exact
// result; they never execute another cleanup pass.
func (svr *Server) Quit(resp rpc.Daemon_QuitServer) error {
	return svr.daemonGate.runQuitOnce(func() error { return svr.quit(resp) })
}

func (svr *Server) quit(resp rpc.Daemon_QuitServer) error {
	releaseAdmission := svr.daemonGate.beginQuit()
	defer releaseAdmission()
	var sendFunc func(string) error
	var level int32
	if resp != nil {
		// QuitRequest carries the CLI's --debug intent; read it so the stream level matches
		// (newServerStreamLogger normalizes a zero/absent level to Info).
		if req, recvErr := resp.Recv(); recvErr == nil {
			level = req.GetLevel()
		}
		sendFunc = func(msg string) error { return resp.Send(&rpc.QuitResponse{Message: msg}) }
	} else {
		sendFunc = func(string) error { return nil }
	}
	logger := newServerStreamLogger(svr.LogFile, level, sendFunc)
	ctx := context.Background()
	if resp != nil {
		ctx = resp.Context()
	}
	ctx = plog.WithLogger(ctx, logger)

	if svr.IsSudo {
		return svr.quitRoot(ctx)
	}
	return svr.quitUser(ctx)
}

func (svr *Server) quitRoot(ctx context.Context) error {
	svr.selectionMu.Lock()
	connects := svr.registry.takeAll()
	svr.clearPartialDataSessions()
	svr.selectionMu.Unlock()
	var errs []error
	for _, conn := range connects.Sort() {
		if err := cleanupConnection(ctx, conn); err != nil {
			errs = append(errs, fmt.Errorf("quit connection %s: %w", conn.GetConnectionID(), err))
		}
	}
	_ = dns.CleanupHosts()
	_ = os.RemoveAll("/etc/resolver")
	if err := svr.cancelDaemon(); err != nil {
		errs = append(errs, err)
	}
	// Root never opens or writes the user Store and never removes user-owned
	// temporary kubeconfig files.
	return errors.Join(errs...)
}

func (svr *Server) quitUser(ctx context.Context) error {
	resources, resourceErr := svr.lifecycleResources()
	var errs []error
	if resourceErr != nil {
		errs = append(errs, resourceErr)
	}

	var targets []string
	if resourceErr == nil {
		all := true
		var err error
		targets, err = svr.disconnectTargets(ctx, &rpc.DisconnectRequest{All: &all})
		if err != nil {
			errs = append(errs, err)
		}
	} else {
		connections, _ := svr.registry.snapshot()
		for _, connection := range connections.Sort() {
			targets = append(targets, connection.GetConnectionID())
		}
	}

	if len(targets) > 0 {
		plog.StepStart(ctx, "Cleaning up connections")
	}
	for _, id := range targets {
		var cleanupErr error
		if resourceErr != nil {
			cleanupErr = svr.cleanupConnectionWithoutGraph(ctx, id, nil)
		} else {
			cleanupErr = svr.deleteConnectionGraphOrFallback(ctx, resources, id)
		}
		if cleanupErr != nil {
			errs = append(errs, fmt.Errorf("quit connection %s: %w", id, cleanupErr))
			continue
		}
		if resourceErr != nil {
			svr.finishRuntimeOnlyConnectionRemoval(id)
			continue
		}
		if finishErr := svr.finishConnectionGraphRemoval(id); finishErr != nil {
			errs = append(errs, finishErr)
		}
	}
	if len(errs) == 0 && len(targets) > 0 {
		plog.StepDone(ctx, "Cleaned up %d connections", len(targets))
	}

	if resources != nil {
		if err := sweepTempKubeconfigFiles(ctx, resources, time.Now(), true); err != nil {
			errs = append(errs, err)
		}
	}

	if err := svr.cancelDaemon(); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		if err := svr.CleanupConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if joined := errors.Join(errs...); joined != nil {
		return errors.Join(config.ErrCleanupFailed, joined)
	}
	return nil
}

const tempKubeconfigMaxAge = 24 * time.Hour

func sweepTempKubeconfigFiles(ctx context.Context, resources *lifecycle.Manager, now time.Time, forceUnreferenced bool) error {
	if resources == nil {
		return nil
	}
	references, err := resourceadapter.TempFileReferences(resources.Snapshot())
	if err != nil {
		return err
	}
	reaper := resourceadapter.TempFileReaper{
		Dir: config.GetTempPath(), References: references, MaxAge: tempKubeconfigMaxAge,
	}
	return reaper.Sweep(ctx, now, forceUnreferenced)
}

func (svr *Server) cancelDaemon() error {
	return svr.daemonGate.cancelDaemon()
}
