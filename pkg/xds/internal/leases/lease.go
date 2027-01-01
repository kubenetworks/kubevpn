package leases

import (
	"context"
	"fmt"
	"net"
	"time"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// WatcherCount returns how many WatchTunIP streams are currently subscribed for an
// owner. Used for observability and to let tests wait until a client has subscribed
// before pushing (a dry-run proposal pushed to no watcher would be lost).
func (s *Manager) WatcherCount(ownerID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.watchers[ownerID])
}

// AgentSessionAlive reports whether the agent identified by podUID currently
// holds a live lease: an allocation whose OwnerID matches, that was created by
// an agent tunnel (IsAgent, so a user connection can never impersonate an
// agent), and whose LastRenew heartbeat is no older than freshness. Agents
// renew every few seconds (keepLeaseAlive), so freshness should be a
// small multiple of that interval.
//
// It is an in-memory read — no k8s API call — so the AgentReconciler can call
// it on every tick without cost.
func (s *Manager) AgentSessionAlive(podUID string, freshness time.Duration) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	alloc, ok := s.allocs[podUID]
	if !ok || !alloc.IsAgent {
		return false
	}
	return time.Since(alloc.LastRenew) <= freshness
}

// notifyWatchers pushes a TunIPResponse to all WatchTunIP subscribers for the given ownerID.
// Must be called with s.mu held.
func (s *Manager) notifyWatchers(ownerID string, resp *Event) {
	for _, watcher := range s.watchers[ownerID] {
		select {
		case watcher.events <- resp:
		default:
		}
	}
}

// WatchTunIP streams IP changes to the caller. Blocks until context is cancelled.
// An active stream acts as an implicit lease renewal — LastRenew is refreshed
// periodically so the LeaseReaper won't reclaim the IP while the stream is alive.
func (s *Manager) Watch(ctx context.Context, ownerID string, send func(*Event) error) error {
	watcher := &ipWatcher{events: make(chan *Event, 4), done: make(chan struct{})}

	s.mu.Lock()
	if _, ok := s.allocs[ownerID]; !ok {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrAllocationNotFound, ownerID)
	}
	s.watchers[ownerID] = append(s.watchers[ownerID], watcher)
	s.renewLease(ownerID)
	// Replay any outstanding dry-run proposal to this (re)subscriber as an initial
	// snapshot. A proposal pushed via notifyWatchers while the client was briefly
	// absent — e.g. mid-reconnect after a xds outage, when a stale watcher
	// channel still lingered — reaches no live client and is otherwise lost: the
	// server keeps the pending intent but never re-pushes it, so the client never
	// confirms and the operator's edit silently stalls. Re-delivering here closes
	// that window. Buffered send mirrors notifyWatchers (the channel is fresh/empty).
	if snap := s.pendingProposalResp(ownerID); snap != nil {
		select {
		case watcher.events <- snap:
		default:
		}
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.removeWatcher(ownerID, watcher)
		s.mu.Unlock()
	}()

	ticker := time.NewTicker(LeaseDuration / 3)
	defer ticker.Stop()

	for {
		select {
		case resp := <-watcher.events:
			// done and a buffered event may become ready together. Revalidate under
			// the same lock used by reapers so a revoked snapshot is never sent.
			s.mu.RLock()
			alloc, ok := s.allocs[ownerID]
			current := ok && (!resp.DryRun && resp.Version == alloc.Version)
			if resp.DryRun {
				_, current = s.pendingProposal[ownerID]
			}
			s.mu.RUnlock()
			if !ok {
				return fmt.Errorf("%w: %s", ErrAllocationNotFound, ownerID)
			}
			if !current {
				continue
			}
			if err := send(resp); err != nil {
				return err
			}
		case <-watcher.done:
			return fmt.Errorf("%w: %s", ErrAllocationNotFound, ownerID)
		case <-ticker.C:
			// Keep the lease alive and re-push the current snapshot. Persistence is NOT done here:
			// this ticker only fires if the stream survives LeaseDuration/3, and a client whose
			// port-forward is flapping never gets that far — which is precisely how the persisted
			// lastRenew came to be frozen while the in-memory lease was fresh. renewLease marks the
			// map dirty and the reaper's fixed-interval tick flushes it, independent of any stream's
			// lifetime.
			s.mu.Lock()
			alloc, ok := s.allocs[ownerID]
			if !ok {
				s.mu.Unlock()
				return fmt.Errorf("%w: %s", ErrAllocationNotFound, ownerID)
			}
			s.renewLease(ownerID)
			resp := &Event{Version: alloc.Version}
			if alloc.IPv4 != nil {
				resp.IPv4 = alloc.IPv4.String()
			}
			if alloc.IPv6 != nil {
				resp.IPv6 = alloc.IPv6.String()
			}
			select {
			case watcher.events <- resp:
			default:
			}
			s.mu.Unlock()
		case <-s.ctx.Done():
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// NotifyIPChange is called by the ConfigMap watcher when an owner's IP changes.
// It updates the allocation, pushes to all watchers, and syncs the envoy rule IP
// so mesh traffic for this owner follows the new TUN IP (the GetTunIP path syncs
// directly; this covers reconcile-driven changes).
func (s *Manager) NotifyIPChange(ownerID string, newIPv4, newIPv6 *net.IPNet) {
	s.mu.Lock()
	alloc, ok := s.allocs[ownerID]
	if !ok {
		alloc = &Allocation{}
		s.allocs[ownerID] = alloc
	}
	var revoked []net.IP
	if alloc.IPv4 != nil && (newIPv4 == nil || !alloc.IPv4.IP.Equal(newIPv4.IP)) {
		revoked = append(revoked, alloc.IPv4.IP)
	}
	if alloc.IPv6 != nil && (newIPv6 == nil || !alloc.IPv6.IP.Equal(newIPv6.IP)) {
		revoked = append(revoked, alloc.IPv6.IP)
	}
	s.revokeRoutes(s.ctx, ownerID, revoked...)
	alloc.IPv4 = newIPv4
	alloc.IPv6 = newIPv6
	alloc.Version = time.Now().UnixNano()

	resp := &Event{Version: alloc.Version}
	if newIPv4 != nil {
		resp.IPv4 = newIPv4.String()
	}
	if newIPv6 != nil {
		resp.IPv6 = newIPv6.String()
	}

	s.notifyWatchers(ownerID, resp)
	s.mu.Unlock()

	s.syncAsync(ownerID, newIPv4, newIPv6)
}

// StartLeaseReaper launches a background goroutine that periodically checks for
// expired allocations and reclaims them.
func (s *Manager) StartLeaseReaper(ctx context.Context) {
	s.run(func(ownerCtx context.Context) {
		reapCtx, cancel := context.WithCancel(ownerCtx)
		stopped := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { cancel(); close(stopped) })
		defer func() {
			if !stop() {
				<-stopped
			}
			cancel()
		}()
		ticker := time.NewTicker(leaseReapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.reapExpiredLeases(reapCtx)
			case <-ownerCtx.Done():
				return
			case <-ctx.Done():
				return
			}
		}
	})
}

func (s *Manager) reapExpiredLeases(ctx context.Context) {
	now := time.Now()
	s.mu.Lock()
	var expired []string
	for ownerID, alloc := range s.allocs {
		if now.Sub(alloc.LastRenew) > LeaseDuration {
			expired = append(expired, ownerID)
		}
	}
	s.mu.Unlock()

	for _, ownerID := range expired {
		s.mu.Lock()
		alloc, ok := s.allocs[ownerID]
		if !ok || time.Since(alloc.LastRenew) <= LeaseDuration {
			s.mu.Unlock()
			continue
		}
		delete(s.allocs, ownerID)
		s.failWatchersLocked(ownerID)
		// Remember the IP so this owner reclaims it on reconnect if still free.
		s.lastIPs[ownerID] = lastIPRecord{v4: alloc.IPv4, v6: alloc.IPv6}
		// Mark when the lease was reaped (only if not already marked, so the abandonment
		// clock starts at the first reap and is not reset by re-reaps). Cleared on GetTunIP.
		if _, marked := s.reapedAt[ownerID]; !marked {
			s.reapedAt[ownerID] = now
		}
		s.mu.Unlock()

		var ipv4, ipv6 net.IP
		if alloc.IPv4 != nil {
			ipv4 = alloc.IPv4.IP
		}
		if alloc.IPv6 != nil {
			ipv6 = alloc.IPv6.IP
		}
		s.revokeRoutes(ctx, ownerID, ipv4, ipv6)
		if err := s.dhcp.ReleaseIP(ctx, ipv4, ipv6); err != nil {
			plog.G(ctx).Warnf("[TunConfig] Failed to release IP %v for expired owner %s: %v", alloc.IPv4, ownerID, err)
		}
		plog.G(ctx).Infof("[TunConfig] Lease expired for owner %s, reclaimed IP %v", ownerID, alloc.IPv4)
	}

	// Persist whenever this tick reclaimed anything OR a renewal has been recorded since the last
	// flush. The renewal case is what keeps the persisted lastRenew honest: it is written here, on a
	// fixed interval, rather than by whichever client stream happens to live long enough to reach
	// its own persist timer. A restart then sees timestamps at most leaseReapInterval old, instead
	// of a frozen one that makes it release a live client's IP.
	if s.allocsDirty.Load() || len(expired) > 0 {
		s.mu.RLock()
		err := s.saveAllocs(ctx)
		s.mu.RUnlock()
		if err != nil {
			plog.G(ctx).Errorf("[TunConfig] Failed to persist allocs: %v", err)
		}
	}

	// Abandonment pass: an owner whose lease was reaped and has not re-acquired within
	// abandonmentTTL (and has no live watcher/alloc) is treated as gone for good (crash /
	// SIGKILL / powered off) — clean up its leftover envoy rules so a stale proxy rule does
	// not linger indefinitely. A sleeping client is unaffected: it re-acquires via GetTunIP
	// on wake (which clears reapedAt) well within the (long) TTL.
	s.reapAbandonedOwners(ctx, now)

	// Drop dry-run proposals whose grace deadline elapsed with no client response
	// (offline/lost push). No IP was rented for a proposal, so there is nothing to
	// release — just revert any operator edit still sitting in TUN_ALLOCS to actual.
	s.expirePendingProposals(ctx)

	// Reclaim bitmap bits that no live allocation owns (e.g. leaked by a crash
	// between renting and persisting). Safe under the single-writer (Recreate)
	// deployment: GetTunIP is mutex-serialized, so no in-flight allocation is
	// misclassified as an orphan.
	s.scrubOrphanBits(ctx)
}

// reapAbandonedOwners removes the envoy rules of owners whose lease was reaped more than
// abandonmentTTL ago and which have not re-acquired (no alloc, no watcher). Candidates are
// collected under the lock; the ConfigMap read-modify-write runs outside it.
func (s *Manager) reapAbandonedOwners(ctx context.Context, now time.Time) {
	var abandoned []string
	s.mu.Lock()
	for owner, t := range s.reapedAt {
		if now.Sub(t) <= abandonmentTTL {
			continue
		}
		if _, hasAlloc := s.allocs[owner]; hasAlloc {
			delete(s.reapedAt, owner) // re-acquired; no longer abandoned
			continue
		}
		if len(s.watchers[owner]) > 0 {
			continue // still connected via a stream; not abandoned
		}
		abandoned = append(abandoned, owner)
		delete(s.reapedAt, owner)
		delete(s.lastIPs, owner)
	}
	s.mu.Unlock()

	for _, owner := range abandoned {
		s.removeEnvoyRulesForOwner(ctx, owner)
	}
}

// expirePendingProposals drops dry-run proposals past their deadline. Proposals hold
// no rented IP, so expiry just clears the intent, bumps the owner's version, and
// overwrites the operator's unconfirmed edit in TUN_ALLOCS with the committed actual.
// Bumping makes the expired edit strictly older, so a lagging read of it is rejected by
// the stale-echo guard and is not re-proposed.
func (s *Manager) expirePendingProposals(ctx context.Context) {
	now := time.Now()
	expired := false
	s.mu.Lock()
	for owner, p := range s.pendingProposal {
		if now.After(p.deadline) {
			delete(s.pendingProposal, owner)
			if a, ok := s.allocs[owner]; ok {
				a.Version = time.Now().UnixNano()
			}
			expired = true
			plog.G(ctx).Debugf("[TunConfig] proposal for owner %s expired (no client response); dropping", owner)
		}
	}
	if expired {
		if err := s.saveAllocs(ctx); err != nil {
			plog.G(ctx).Warnf("[TunConfig] revert TUN_ALLOCS after proposal expiry: %v", err)
		}
	}
	s.mu.Unlock()
}

// renewLease refreshes LastRenew for the given ownerID and marks the lease map for persistence.
// Caller must hold s.mu.
//
// Marking dirty rather than writing through keeps renewal cheap (it happens per stream subscribe and
// per GetTunIP) while still guaranteeing the renewal reaches TUN_ALLOCS: the reaper's tick flushes
// it within leaseReapInterval. What must never happen again is a renewal that only ever exists in
// memory — see the allocsDirty field comment.
func (s *Manager) renewLease(ownerID string) {
	if alloc, ok := s.allocs[ownerID]; ok {
		alloc.LastRenew = time.Now()
		s.allocsDirty.Store(true)
	}
}

func (s *Manager) removeWatcher(ownerID string, target *ipWatcher) {
	watchers := s.watchers[ownerID]
	for i, watcher := range watchers {
		if watcher == target {
			s.watchers[ownerID] = append(watchers[:i], watchers[i+1:]...)
			break
		}
	}
	if len(s.watchers[ownerID]) == 0 {
		delete(s.watchers, ownerID)
	}
}

// failWatchersLocked terminates subscriptions whose allocation was deleted.
// Caller holds s.mu; no channel is closed while notifyWatchers can send to it.
func (s *Manager) failWatchersLocked(ownerID string) {
	for _, watcher := range s.watchers[ownerID] {
		close(watcher.done)
	}
	delete(s.watchers, ownerID)
}
