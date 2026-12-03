package action

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// Quit handles the Quit RPC, attempting every connection cleanup before stopping
// the daemon. Failed user graphs remain CleanupPending for the next startup.
func (svr *Server) Quit(resp rpc.Daemon_QuitServer) error {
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
	svr.selectionMu.Unlock()
	var errs []error
	for _, conn := range connects.Sort() {
		if err := cleanupConnection(ctx, conn); err != nil {
			errs = append(errs, fmt.Errorf("quit connection %s: %w", conn.GetConnectionID(), err))
		}
	}
	_ = dns.CleanupHosts()
	_ = os.RemoveAll("/etc/resolver")
	svr.cancelDaemon()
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
			connection, _ := svr.registry.find(id)
			cleanupErr = cleanupConnection(ctx, connection)
		} else {
			key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: id}
			record := resources.Snapshot().Resources[key]
			if record != nil && record.Phase != lifecycle.PhaseRemoved {
				cleanupErr = resources.Delete(ctx, key)
			} else {
				connection, _ := svr.registry.find(id)
				cleanupErr = cleanupConnection(ctx, connection)
			}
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
		referenced := map[string]struct{}{}
		for key, record := range resources.Snapshot().Resources {
			if key.Kind == lifecycle.KindTempKubeconfig && record.Phase != lifecycle.PhaseRemoved && record.ObjectRef.Path != "" {
				referenced[filepath.Clean(record.ObjectRef.Path)] = struct{}{}
			}
		}
		if err := util.CleanupUnreferencedTempKubeConfigFiles(referenced); err != nil {
			errs = append(errs, err)
		}
	}

	svr.cancelDaemon()
	if len(errs) == 0 {
		if err := svr.CleanupConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	} else {
		// Preserve a legacy retry snapshot even when the lifecycle Store cannot be
		// opened. Completed connections are excluded by OffloadToConfig.
		if err := svr.OffloadToConfig(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (svr *Server) cancelDaemon() {
	if svr.Cancel != nil {
		svr.Cancel()
		svr.Cancel = nil
	}
}
