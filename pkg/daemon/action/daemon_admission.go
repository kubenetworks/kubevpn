package action

import (
	"sync"

	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// daemonLifecycleGate closes admission before Quit enumerates resources and
// joins every previously admitted mutation. The closed state is terminal because
// a successful Quit stops this daemon process.
type daemonLifecycleGate struct {
	admission  sync.Mutex
	operations sync.RWMutex
	quitting   bool

	// quitOnce makes concurrent and repeated Quit calls wait for and share the
	// first cleanup result instead of entering beginQuit or cleanup again.
	quitOnce sync.Once
	quitErr  error

	// cancelMu owns the shutdown callback. cancelDaemon atomically takes it so
	// only one caller can close the HTTP server and logging.
	cancelMu sync.Mutex
	cancel   func()
}

func (g *daemonLifecycleGate) acquire() (func(), error) {
	g.admission.Lock()
	defer g.admission.Unlock()
	if g.quitting {
		return nil, lifecycle.ErrParentDeleting
	}
	g.operations.RLock()
	return g.operations.RUnlock, nil
}

func (g *daemonLifecycleGate) beginQuit() func() {
	g.admission.Lock()
	g.quitting = true
	g.admission.Unlock()
	g.operations.Lock()
	return g.operations.Unlock
}

func (g *daemonLifecycleGate) runQuitOnce(run func() error) error {
	g.quitOnce.Do(func() { g.quitErr = run() })
	return g.quitErr
}

func (g *daemonLifecycleGate) setCancel(cancel func()) {
	g.cancelMu.Lock()
	g.cancel = cancel
	g.cancelMu.Unlock()
}

func (g *daemonLifecycleGate) cancelDaemon() {
	g.cancelMu.Lock()
	cancel := g.cancel
	g.cancel = nil
	g.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (svr *Server) admitMutation() (func(), error) {
	return svr.daemonGate.acquire()
}
