package action

import (
	"errors"
	"fmt"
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
	g.quitOnce.Do(func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				// A panicking cleanup must not turn into a successful Once result.
				// Still attempt the one server shutdown; cancelDaemon converts a
				// secondary Cancel panic into an error instead of losing the result.
				g.quitErr = errors.Join(fmt.Errorf("daemon quit cleanup panicked: %v", recovered), g.cancelDaemon())
			}
		}()
		g.quitErr = run()
	})
	return g.quitErr
}

func (g *daemonLifecycleGate) setCancel(cancel func()) (previous func()) {
	g.cancelMu.Lock()
	previous = g.cancel
	g.cancel = cancel
	g.cancelMu.Unlock()
	return previous
}

func (g *daemonLifecycleGate) cancelDaemon() (err error) {
	g.cancelMu.Lock()
	cancel := g.cancel
	g.cancel = nil
	g.cancelMu.Unlock()
	if cancel == nil {
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("daemon shutdown callback panicked: %v", recovered)
		}
	}()
	cancel()
	return nil
}

func (svr *Server) admitMutation() (func(), error) {
	return svr.daemonGate.acquire()
}
