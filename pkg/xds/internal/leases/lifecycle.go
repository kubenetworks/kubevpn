package leases

import (
	"context"
	"errors"
	"net"
)

// ErrAllocationNotFound terminates a Watch whose owner has no live allocation.
var ErrAllocationNotFound = errors.New("tun IP allocation not found")

type ipWatcher struct {
	events chan *Event
	done   chan struct{}
}

// Request contains parsed allocation intent, independent of the RPC protocol.
type Request struct {
	OwnerID    string
	ExcludeIPs []net.IP
	ConfirmIP  net.IP
	Hostname   string
	IsAgent    bool
}

// Event is an immutable allocation or proposal snapshot delivered to a subscriber.
type Event struct {
	IPv4    string
	IPv6    string
	Version int64
	DryRun  bool
}

// Callbacks connect committed lease changes to the Envoy configuration adapter.
type Callbacks struct {
	Sync   func(context.Context, string, *net.IPNet, *net.IPNet)
	Remove func(context.Context, string)
}

// SetRouteRevoker installs the data-plane revocation callback. It is called
// synchronously before an allocation's IP is released back to DHCP.
func (s *Manager) SetRouteRevoker(revoke func(context.Context, string, ...net.IP)) {
	if revoke == nil {
		revoke = func(context.Context, string, ...net.IP) {}
	}
	s.mu.Lock()
	s.revokeRoutes = revoke
	s.mu.Unlock()
}

// AuthorizeRoute atomically validates the current allocation and registers its
// route. Holding the read lock through register gives the lease manager and
// Router a single Manager -> Router lock order and prevents revoke races.
func (s *Manager) AuthorizeRoute(ownerID string, ip net.IP, register func() bool) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	alloc, ok := s.allocs[ownerID]
	if !ok || ip == nil || register == nil {
		return false
	}
	if (alloc.IPv4 != nil && alloc.IPv4.IP.Equal(ip)) || (alloc.IPv6 != nil && alloc.IPv6.IP.Equal(ip)) {
		return register()
	}
	return false
}

func (s *Manager) run(fn func(context.Context)) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return
	}
	s.workers.Add(1)
	go func() { defer s.workers.Done(); fn(s.ctx) }()
}

func (s *Manager) syncAsync(owner string, v4, v6 *net.IPNet) {
	s.run(func(ctx context.Context) { s.syncEnvoyRuleIP(ctx, owner, v4, v6) })
}

// Close cancels and joins the reaper and all callbacks owned by this manager.
func (s *Manager) Close() {
	s.workerMu.Lock()
	s.closed = true
	s.cancel()
	s.workerMu.Unlock()
	s.workers.Wait()
}
