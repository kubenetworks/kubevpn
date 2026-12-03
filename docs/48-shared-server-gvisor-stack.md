# Per-Client Gvisor Stack with Control/Data Plane Separation

## 1. Problem

The server (traffic manager) needs to balance three concerns:

1. **Session continuity**: pool-slot tunnel drops must not kill gvisor TCP sessions (SSH, SCP).
2. **Client isolation**: one slow client must not block other clients' gvisor stacks.
3. **Heartbeat request isolation**: business-queue congestion should not prevent sending probes.
   Replies and the outer transport still depend on data-path progress, so this cannot guarantee
   liveness during congestion.

Additionally, packet drops on the client side (from `trySendToSlot` when a slot buffer is full)
cause OS TCP to enter RTO exponential backoff (1–7 s stalls), degrading SCP throughput.

## 2. Design

### 2.1 Per-Client Gvisor Stack (Server Side)

Each client (identified by TUN IP) gets an independent gvisor stack whose lifetime is the
**client session** — outliving individual pool-slot connections but isolated from other clients.

```
Client A (1 data slot) ─┐
                         ├→ Stack-A (lifetime: client A session) → TCPForwarder → cluster
Client A reconnects ─────┘

Client B (1 data slot) ─┐
                         ├→ Stack-B (lifetime: client B session) → TCPForwarder → cluster
Client B reconnects ─────┘

Inter-client (A→B): direct forwarding via Router (no gvisor stack involved)
```

### 2.2 Control/Data Plane Separation (Client Side)

```
Data Plane:
  TUN → routeOutbound → tunInbound → runConnPool → slot[0].inbound (blocking) → writeToConn
                                                         ↑ backpressure propagates to OS TCP

Control Plane:
  heartbeats() → controlSlot.inbound → writeToConn (independent TCP conn)
                      ↑ requests bypass the business queue
```

| Connection | Type Prefix | Server Behavior | Router |
|------------|-------------|-----------------|----------|
| Data slot (×1) | `packetTypeToGvisor` (0x01) | `AddRoute` + gvisor inject | Registered |
| Control slot (×1) | `packetTypeControl` (0x02) | `handleControlConn` | NOT registered |

Both conns use the **same TCP forwarding endpoint 10801**, not xDS 9002. SSH/port-forward
still shares an outer TCP transport. Dispatch uses the single data slot with no
slot-selection parsing/hash; there is no pool-size setting or override. `connSlot`
lifecycle, queues, deadlines and batching are retained, as is concurrent handling of
business flows.
This stability increment changes neither the wire format nor the one-data/one-control
default, and adds no CLI or protocol. Framing remains `[uint16 length][payload]` with
0..65535 payload bytes; oversized writes are rejected before I/O, short receive buffers
make the stream unusable, and partial frames are not replayed (see [18](18-gvisor-network-stack.md#7-protocol-encapsulation)).

## 3. Protocol: `packetTypeControl`

```go
packetTypeToTUN    byte = 0  // gvisor-processed → write to TUN
packetTypeToGvisor byte = 1  // raw IP → inject into gvisor stack
packetTypeControl  byte = 2  // control frame (heartbeat ICMP)
```

The **first datagram** on a conn declares its type:
- Data conn: first packet has prefix 0x00 or 0x01 → normal data path
- Control conn: first packet has prefix 0x02 → server enters `handleControlConn`

### Server `handleControlConn`

- Does **NOT** call `AddRoute` (conn never appears in Router)
- Does **NOT** participate in data routing
- Reads heartbeat ICMP echo and creates/retains the per-client stack for lifecycle compatibility
- Synthesizes the echo reply directly and writes it inline on the SAME control conn; no gvisor
  injection, route lookup or registered data conn is used for the heartbeat reply
- Read deadline: KeepAliveTime×3 (5 s heartbeats normally keep it active; stalls can still time out)

### Client `controlSlot`

- `role: slotRoleControl` → sends `packetTypeControl` declaration on connect
- No `registrations` (no route announcement needed)
- No `interClientInbound` (pure control, no data)
- `heartbeats()` writes ONLY to controlSlot

## 4. Data Plane: Blocking Backpressure

`runConnPool` uses blocking channel sends for data packets:

```go
select {
case t.slots[0].inbound <- packet: // default; only multi-slot tests hash for selection
case <-ctx.Done():
    packet.release()
    return
}
```

Backpressure chain: slot full → runConnPool blocks → tunInbound full → routeOutbound blocks →
pumpTun stops reading TUN. Queue admission is cancellable so shutdown can release blocked
producers. This removes the former default `trySendToSlot` full-queue drop path; it does not
eliminate all packet loss, TCP RTOs, or application timeouts, and makes no throughput claim.

## 5. Per-Client Stack Lifecycle

| Event | Action |
|-------|--------|
| First cluster-bound packet or control probe from new client IP | Create per-client stack + output loop; arm grace if no data route exists |
| Data route registered/reconnected | Invalidate grace epoch and stop timer; retain current stack |
| All data conns for client removed | Arm one grace interval (KeepAliveTime×3 = 180 s) |
| More control probes while no data route exists | Do not refresh an already armed interval |
| Grace timer fires | Retire only the expected stack with the current armed epoch and no data route; cancel outside locks |
| Stack context canceled (including shutdown) | Destroy stack, join owned output loop, then close `clientStack.done` |

### Why 180 s grace period

Port-forward reconnections typically complete in 10–15 s. The grace period (3× `KeepAliveTime`, not the 5 s heartbeat interval)
covers brief transport gaps. After 180 s without a data route, the server retires that stack;
this is a resource-retention policy, not proof that the client process is gone.

### Serialized grace transitions

`tunnel.Router` owns its route table and one explicit `peerRegistry`. Route membership
changes synchronously invoke that registry inside the same transaction, with lock order
router mutex → registry mutex. Handler constructors no longer replace route callbacks;
multiple listeners share the registry. Transitions only update state/timers: no socket
I/O, logging, or router reentry. Stack construction and destruction occur outside locks.
The registry counts candidate construction as well as published output/destruction
workers, so terminal `Close` joins unpublished and retiring peers too.

`endpoint.Serve` calls `Start(serviceContext)` before accepting connections and calls `Close`
after accepted handlers join. A connection context never becomes the peer parent.
Ordinary EOF or connection cancellation retains peers; server TUN fatal completion
terminates the service. The separate `tunBridge` owns queue/admission/stop/drain state;
its terminal stop does not stop the route table.

`armGraceLocked` captures both the stack pointer and `graceEpoch`. `expireGrace` validates
that the client map still contains that expected stack, the same epoch is armed, and there
is no current data route. Data registration invalidates the epoch even if `Timer.Stop`
loses a race with an already scheduled callback. Late callbacks therefore cannot delete a
restored stack or its replacement.

A stack created by control traffic before any data registration gets one bounded grace
interval. Repeated probes do not extend that stack's armed interval; successful data
registration cancels it. `clientStack.done` tracks completion of its owned output loop and
`stack.Destroy`, not a join guarantee for all foreign-library goroutines.

### Data slot timeout and session retention

1. The watchdog requires a correlated reply, normally over the dedicated control conn;
   registration still creates the independent route required for reverse data traffic.
2. With the single-data-slot default, losing that conn temporarily removes the return route;
   there are no other active data slots to guarantee uninterrupted routing.
3. The slot auto-reconnects (`connSlot.run` loop) and registers its route immediately.
4. The shared per-client gvisor stack and grace timer retain TCP session state across brief gaps,
   including idle sessions. Retention does not depend on four slots and cannot guarantee that
   application timeouts or a prolonged outage will not end a session.

## 6. Safety Properties

### 6.1 Session continuity

A pool-slot drop removes one conn from Router but the client's stack is intact. Gvisor's TCP
state (seq, window, congestion) survives. When the slot reconnects, responses flow through the
new conn.

### 6.2 Client isolation

Per-client server stacks do not terminate arbitrary missing peers. A VPN-pool destination
with no registered route is dropped before `getOrCreateClientStack`; eligible packets receive
a rate-limited gateway-sourced ICMP unreachable through the incoming data conn. Consequently
promiscuous/spoofing mode remains available for legitimate cluster forwarding, but cannot
produce an echo reply or TCP handshake impersonating an offline interIP. Registered
inter-client direct routes and stack retention across reconnects are unchanged.

Each client's `readFromEndpointWriteToRoute` is independent and uses
`WriteToRoutePacket(ctx, dstKey, pkt)`. A blocked client enqueue does not hold the hub or
membership mutex, so it does not serialize unrelated route operations. This does not
promise isolation from shared process resources or the outer transport.

The native server-TUN return path has the same isolation boundary. Its formerly
shared synchronous `routeTun` write is now only a non-blocking demultiplexer into
per-destination dispatchers. Each worker can apply backpressure to its own client,
but a full 32-packet handoff queue drops only that client's packet and records
`dispatch_queue_full`. Route removal cancels without waiting under route locks;
`routeTun` joins all current and previously deleted workers during shutdown.

Each `ConnList` snapshots member identities and validates them before I/O. Failure removal
checks both list and member identity, so stale writes cannot remove re-added/replacement
routes. Socket writes, enqueue, and Close run outside metadata locks. Buffered admission
cancellation does not evict healthy routes; raw gate cancellation before I/O leaves the
conn intact, whereas cancellation during active raw I/O closes the selected conn. A partial
frame error never falls back or resends; positive short writes continue on the same conn.

The `bufferedTCP` stop callback removes routes and registration refuses closed writers.
Its final drain joins admission, and its connection owner separately joins the writer with
`waitRun`. The private `tunBridge.send`/`stop` similarly use stop/join/drain without closing
the data channel. Server-role `tunHandler.FatalOnReturn` makes device completion terminal
for `endpoint.Serve`, which cancels and joins accepted handlers before closing service peers;
ordinary TCP EOF is not fatal. Root-client completion remains owned by `network.Runtime`.

### 6.2.1 Resource-budget isolation

The service-owned `resourceController` adds per-client and global admitted-byte limits on
top of per-client stacks and writer queues. `clientStack.account` is stable for the stack
lifetime, while `bufferedTCP.budgetAccount` caches the current source identity and refreshes
on source changes or closed generations. These are lookup caches only; `resourceController`
remains the canonical owner of byte accounting and timer state.

A flooding client reaches its own 16 MiB high water before the 128 MiB global limit, so its
new business packets are dropped without closing routes or blocking other clients' stacks.
Global shedding is reserved for aggregate overload. Existing queued packets drain normally,
and low-water recovery does not require reconnecting. Control replies remain outside
business-budget shedding, subject to the shared outer-transport limitation below.

Route removal arms an independent account grace epoch. Accounts with outstanding packets
survive expiry in retiring state until final release; same-IP reconnects reactivate them,
so old/new connection generations cannot each obtain a fresh allowance. `peerRegistry.Close`
joins owned workers before closing the controller. See
[18](18-gvisor-network-stack.md#75-server-resource-budgets-resource_budgetgo) for accounting,
ownership, thresholds, and the memory classes outside this budget.

### 6.3 Heartbeat independence

`controlSlot` has its own queue and TCP conn, so heartbeat requests bypass the business queue.
It uses the same forwarding endpoint (10801), not xDS (9002), and the outer SSH/port-forward
TCP transport is still shared. Replies return inline on the control conn and must pass
`HeartbeatStats.observeReply` correlation checks. An outer-transport stall can therefore still
delay replies and trigger recovery; there is no absolute liveness guarantee.

## 7. Implementation

### Key types

```go
type clientStack struct {
    endpoint   *channel.Endpoint
    stack      *stack.Stack
    cancel     context.CancelFunc
    account    *resourceAccount // canonical budget identity for this stack
    done       chan struct{} // owned output loop + stack destruction completed
    graceTimer graceTimer
    graceEpoch uint64
    graceArmed bool
}

type peerRegistry struct {
    table   *routeTable
    writer  *routeWriter
    newStack stackConstructor
    ctx      context.Context // explicit service parent
    mu       sync.Mutex
    clients  map[string]*clientStack
    workers  sync.WaitGroup // construction + output + destruction
    resources *resourceController // global/per-client byte budgets and account grace
}

type gvisorTCPHandler struct {
    *peerRegistry
    runtime *serverRuntime
}

type connSlot struct {
    ...
    role slotRole // slotRoleControl = heartbeat only, no Router
}
```

### Files

| File | Role |
|------|------|
| `pkg/tunnel/packet.go` | `packetTypeControl` constant |
| `pkg/tunnel/server.go`, `peers.go` | Connection handler; service-owned stacks, grace epochs and worker joins |
| `pkg/tunnel/server_endpoint.go` | First-packet detection, routing and endpoint injection |
| `pkg/tunnel/client.go` | controlSlot, blocking runConnPool, heartbeats via controlSlot |
| `pkg/tunnel/slot.go`, `attempt.go` | Long-lived queue/retry loop; single-dial handshake, failure timestamp and joined pumps |
| `pkg/tunnel/server_runtime.go`, `route_table.go`, `route_writer.go`, `bridge.go` | Runtime composition, route/member identity transactions and separately owned TUN bridge |
| `pkg/tunnel/resource_budget.go` | Atomic byte accounts, overload hysteresis, and reconnect-safe account grace |
| `pkg/internal/wire` | Framing, uint16 limits, damaged-stream closure and reusable batch socket writer |
| `pkg/tunnel/internal/netstack` | Stateless stack construction and TCP/UDP/ICMP forwarders |

## 8. Resource Usage

- Per-client stack ≈ 2–4 MB (TCP buffers, forwarder goroutines)
- 50 clients ≈ 100–200 MB; traffic manager pod (512 MB–1 GB) handles this comfortably
- 2 conns per client by default (1 data + 1 control), down from the historical 4 data + 1 control
- Each client: 1 stack reader goroutine (lightweight)
- Tunnel-owned admitted packet buffers: 16 MiB high / 12 MiB low per client;
  128 MiB high / 96 MiB low globally. These budgets are additional to the stack estimates
  above and deliberately leave at least 384 MiB of the documented 512 MiB lower envelope
  for non-tunnel allocations.

## 9. Related

- [03-dhcp-ip-allocation.md](03-dhcp-ip-allocation.md) — per-client TUN IP uniqueness
- [08-heartbeat-health.md](08-heartbeat-health.md) — heartbeat protocol, KeepAliveTime
- [41-five-tuple-pool-dispatch.md](41-five-tuple-pool-dispatch.md) — slot hash design
- [47-portforward-blackhole-liveness.md](47-portforward-blackhole-liveness.md) — client-side liveness watchdog
