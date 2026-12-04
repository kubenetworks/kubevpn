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

func (svr *Server) admitMutation() (func(), error) {
	return svr.daemonGate.acquire()
}
