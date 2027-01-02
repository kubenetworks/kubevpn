# Lease-Bound Route Registration

## 1. Problem

Issue #842 showed that DHCP lease ownership and data-plane route ownership were
independent. A client could lose its lease, keep announcing its old TUN IP, and
reconnect after another client received that IP. Because a `ConnList` prepends its
newest member, the old client then received the new client's replies.

The fix is not to tune allocation timing. The data plane now enforces the same
ownership relation as the lease manager.

## 2. Invariants

A production traffic manager maintains these invariants:

1. Every accepted data-route member has an OwnerID and a current allocation for
   the announced source IP.
2. Authorization and route insertion are atomic with respect to lease revocation.
3. An allocation's old routes are revoked synchronously before its IP returns to
   the DHCP bitmap.
4. A Watch whose allocation disappears terminates; it cannot renew a nonexistent
   allocation.
5. Route authorization fails closed until xDS has initialized the lease manager.

Control connections are exempt from identity registration because they never
become route members.

## 3. Identity frame

A data connection sends an identity frame before its ICMP route announcements or
any business packet:

```
[kind=3][uint16 big-endian OwnerID length][OwnerID bytes]
```

OwnerID must be nonempty, at most 255 bytes, and the declared length must exactly
match the remaining frame. Empty, truncated, oversized, length-mismatched, and
repeated identity frames are rejected. The length prefix also prevents an old
server from interpreting a textual OwnerID as a valid IP packet.

The ordinary Runtime passes `network.Config.OwnerID` through
`endpoint.Forwarder` and `tunnel.DialConfig`. Node-agent tunnels use the same
`resolveTunIPOwner` result for both `GetTunIP` and the data identity, so the two
cannot drift apart.

## 4. Atomic authorization

Each route member stores `(conn, OwnerID)`. Registration has two paths:

- **Existing member:** `(conn, OwnerID, srcIP)` is already present, so the packet
  uses the membership fast path without entering the lease manager.
- **New member:** the Router calls `leases.Manager.AuthorizeRoute` with a
  registration closure. The manager holds `s.mu.RLock`, verifies that the current
  allocation contains the IP, and executes the closure before releasing the lock.
  The closure takes `routeTable.mu` and inserts the member.

The lock order is always:

```
lease Manager -> routeTable -> ConnList / peer registry
```

The Router never calls back into the Manager while holding `routeTable.mu`.
Consequently, a registration either completes before revocation and is removed by
it, or starts after revocation and fails validation. There is no
check-then-register window and no per-packet lease lookup on the forwarding hot
path.

## 5. Revocation

`Router.RevokeRoutes` removes exact `(OwnerID, IP)` members, reuses the normal
empty-route lifecycle, and closes an affected connection only when it has no
remaining route family. An IPv4-only change therefore does not needlessly close a
connection that still owns an IPv6 route. Other owners on the same `ConnList` are
untouched. A fully revoked connection is tombstoned before the Router lock is
released, so a same-owner lease reacquisition cannot revive that old connection
between the route removal and `Close`; a fresh connection is required.

The Manager invokes revocation before DHCP release on every path that can make an
address invalid:

- expired-lease reaping;
- ExcludeIPs-driven dual-stack reallocation;
- persistence-failure rollback;
- confirmed single-family hot updates;
- `NotifyIPChange`, only for families actually replaced;
- startup cleanup of expired persisted allocations (normally a no-op because a
  new Router has no connections).

Unused paired allocations and orphan bitmap bits were never published as valid
allocations, so strict authorization cannot have produced routes for them.

## 6. Startup and compatibility

`trafficmanager.Run` creates the shared Router and enables required authorization
before starting either VPN or xDS. Until xDS installs the lease authorizer, data
routes are rejected. Once initialized, `xds.Run` connects the same Router's
authorizer and revocation callback to the lease Manager.

**The production protocol is intentionally strict:** a data connection without an
identity frame is rejected, so an old client must be upgraded before connecting
to a new traffic manager. A new client sending identity to an old server may
continue after the old server discards that non-IP frame, but the old server does
not provide lease-bound routing. Both ends must be upgraded for the guarantee.

A forwarding TUN with a static `net=` address has no server-issued allocation and
is rejected at startup with instructions to use DHCP. Every self-DHCP tunnel keeps
renewing its lease, not only node agents. If renewal returns a replacement address,
the heartbeat stops instead of marking an unusable old TUN as healthy; the agent
reconciler can then recreate the tunnel with the replacement address.

This mechanism addresses accidental stale-client conflicts. OwnerID is an
allocation identity, not a cryptographic authentication token.

## 7. Watch and hot updates

`WatchTunIP` returns gRPC `NotFound` when no allocation exists. Reaping or rolling
back an allocation also closes the subscription's `done` signal. On the client,
self-heal `GetTunIP` failure ends that watch iteration instead of falling back to
a lease-less subscription; the existing outer retry loop tries allocation again.

A normal IP push does not terminate the subscription. After `ChangeTunIP`, the
client wakes the tunnel heartbeat loop. The loop sends route announcements when
a family changed or when a changed lease version explicitly requests same-IP
reassertion. Announcements are queued only when all families can be queued;
otherwise the request remains pending and a later heartbeat retries. This is
required because revoking the old route while leaving another address family
intact does not force a reconnect, and an idle client otherwise has no inbound
route for its new or reissued address. A same-version self-heal does not create a
duplicate announcement on every transport reconnect.

## 8. Verification

The no-cluster integration coverage includes:

- the complete #842 expiry, IP reuse, stale reconnect, and reply-routing story;
- strict identity parsing and production rejection of legacy data connections;
- authorization fail-closed startup and same-owner reconnect behavior;
- exact dual-stack revocation and rollback/reallocation paths;
- deterministic registration-versus-reaping interleaving;
- Watch `NotFound` and client retry behavior;
- proactive IPv4 and IPv6 registration on an existing, non-reconnecting data
  connection.

Related: [03-dhcp-ip-allocation.md](03-dhcp-ip-allocation.md),
[09-tun-ip-hot-update.md](09-tun-ip-hot-update.md), and
[51-idle-client-route-registration.md](51-idle-client-route-registration.md).
