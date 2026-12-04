package action

import (
	"context"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// Server implements the gRPC Daemon service. Session membership belongs to registry;
// resource setup and cleanup run outside its lock.
type Server struct {
	rpc.UnimplementedDaemonServer
	Cancel func()
	// GetClient returns a cached client for the peer daemon.
	GetClient func(isSudo bool) (rpc.DaemonClient, error)
	// InvalidateClient drops a failed peer client; it may be nil in tests.
	InvalidateClient func(isSudo bool)
	IsSudo           bool
	LogFile          *lumberjack.Logger

	// dnsMu serializes DNS setup/teardown across data sessions.
	dnsMu    sync.Mutex
	registry connectionRegistry
	// selectionMu serializes Store/runtime selection with connection finalization.
	// It never covers adapter, peer-daemon, or other RPC calls.
	selectionMu sync.Mutex
	// connectMu serializes connect decisions through cleanup, setup and publication.
	connectMu  sync.Mutex
	daemonGate daemonLifecycleGate
	// persistMu serializes registry snapshots, full recovery batches, and persisted-state replacement.
	persistMu sync.Mutex
	// newDataSession substitutes privileged setup in daemon integration tests.
	newDataSession func(*handler.DataSession) handler.DataPlane
	// partialDataSessions distinguishes failed initialization retained for cleanup
	// retry from healthy legacy test/runtime sessions with a nil context.
	partialSessionsMu   sync.Mutex
	partialDataSessions map[handler.Connection]struct{}

	// User-daemon lifecycle coordination. Runtime sync entries also retain
	// partially-created sessions until their graph cleanup succeeds.
	resourcesMu       sync.Mutex
	resources         *lifecycle.Manager
	resourceStore     lifecycle.Store
	openResourceStore func() (lifecycle.Store, error)
	resolveSyncSource func(context.Context, *handler.ConnectOptions, string, string) (string, string, error)
	syncRuntimeMu     sync.Mutex
	syncRuntimes      map[string]*syncRuntime
	syncAdmissionMu   sync.Mutex
	syncAdmission     map[string]*sync.Mutex

	// SSH server state is independent of DNS and connection membership.
	sshMu         sync.Mutex
	sshServerIP   string
	sshCancelFunc context.CancelFunc

	// User daemon's cached root-daemon liveness snapshot.
	healthMu    sync.RWMutex
	sudoHealth  map[string]tunIP
	sudoHealthy bool
	ID          string
}
