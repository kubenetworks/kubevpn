# Per-Client Server-TUN Dispatch Isolation Design

Date: 2026-11-30
Status: Approved design

## 1. Background and observed symptom

A one-off field observation involved two computers connected through KubeVPN to the
same cluster and namespace:

1. Computer A ran `kubectl get` against an external apiserver IP or DNS name.
   Requests were sometimes fast and sometimes ended with `dial tcp ... i/o timeout`.
2. Computer B appeared to have an unhealthy KubeVPN connection.
3. After B ran `kubevpn quit`, A appeared to recover.

The event happened once. No packet capture, route snapshot, daemon log, or
traffic-manager diagnostic log was retained, so the temporal association with B's
`quit` is a clue rather than proof of causality.

KubeVPN encapsulates IP packets, including inner application TCP, in TLS/TCP and
normally forwards them through `kubectl port-forward` or SSH. Outer TCP loss can
therefore stall all flows sharing that transport through in-order delivery and RTO
head-of-line blocking. Separate computers normally have separate outer connections,
however, so single-connection TCP-over-TCP does not by itself explain B affecting A.

A's external apiserver is expected to bypass the TUN through the API-server route
exclusions. Consequently, this design does not claim that the tunnel defect below
fully explains the observed external `dial tcp` timeout.

## 2. Confirmed code defect

The traffic manager has one `serverTransport.routeTun` goroutine for packets read
from the shared server TUN. It currently calls `routeWriter.writeToRoutePacket`
synchronously for every destination (`pkg/tunnel/server_device.go`). For a normal
buffered connection, that call waits when the destination's bounded
`bufferedTCP.ch` is full (`pkg/tunnel/buffered_conn.go`).

If client B's outer TCP stalls, its writer and connection queue can remain full.
The shared `routeTun` then waits on B and cannot dispatch later packets for A.
Closing B through `quit` releases the wait, which is consistent with the observed
recovery association. This is a confirmed cross-client coupling path, but not a
proven root cause of the one-off apiserver incident.

The per-client gVisor output path already has one goroutine per client and does not
need another dispatcher. The defect addressed here is specifically the shared
server-TUN return path.

## 3. Goals

- A slow or blocked client must not stop the shared `routeTun` from dispatching
  packets to other clients.
- Preserve per-destination FIFO ordering within the server-TUN dispatch path.
- Reuse the existing route lookup, newest-connection selection, zero-progress
  fallback, buffered connection writer, and packet ownership contracts.
- Keep every queue and every worker lifecycle bounded and explicitly cleaned up.
- Attribute queue-full drops to the affected destination without per-packet warning
  log floods.
- Add a real multi-client regression test that fails on the current synchronous
  implementation.

## 4. Non-goals

- Do not replace the outer TCP transport with UDP or QUIC.
- Do not change TCP congestion control, RTO, keepalive, or deadline settings.
- Do not change the CLI, command behavior, wire protocol, or protobuf definitions.
- Do not change the blocking backpressure policy of per-client gVisor output loops.
- Do not change proxy route learning, API-server bypass routing, DHCP allocation,
  or Envoy/node-agent behavior.
- Do not assert that this fix resolves the uninstrumented external-apiserver event.

## 5. Architecture

Add an unexported `clientDispatcher` in `pkg/tunnel`, implemented in a focused
`route_dispatcher.go` file. Each destination route (client TUN IP) has at most one
dispatcher for the server-TUN path:

```text
                         ┌─ dispatcher A queue → worker A → A current route → socket A
server TUN → routeTun ───┼─ dispatcher B queue → worker B → B current route → socket B
                         └─ dispatcher C queue → worker C → C current route → socket C
```

`routeTun` performs only route lookup and non-blocking dispatcher admission. It no
longer calls the potentially blocking `writeToRoutePacket` directly.

Each dispatcher owns one FIFO channel and one worker goroutine. The worker calls
the existing `routeWriter.writeToRoutePacket` for each packet. This preserves the
current connection membership validation, newest-first selection, fallback, partial
write handling, and buffered writer behavior.

The dispatcher belongs to the destination route, not to one TCP connection. A
reconnect for the same live route therefore reuses the dispatcher and the worker's
next route lookup selects the current connection.

The per-client gVisor output path continues to call `writeToRoutePacket` directly.
It is already isolated by a goroutine per stack and retains its existing blocking
backpressure semantics.

## 6. Queue admission and capacity

The dispatcher input queue has a fixed, unexported capacity of 32 packets. It is a
handoff queue, not a second deep socket buffer: a healthy worker normally hands the
packet promptly to the existing `bufferedTCP` queue. The smaller limit avoids adding
another `MaxSize=256` queue per active destination and bounds the additional
worst-case pinned packet storage at approximately 2 MiB per active destination when
all packets use 64 KiB buffers.

Admission follows these rules:

1. Look up the current route and its dispatcher under the route-table lock.
2. If no route exists, return `errNoRoute`; no dispatcher is created.
3. Lazily create the dispatcher on the first server-TUN packet for a live route.
4. Attempt a non-blocking send while holding the dispatcher admission read lock.
5. If the queue is full, do not wait, close the connection, or evict the route.
   Report `dispatch_queue_full` for that destination and let `routeTun` release its
   packet reference.
6. If admission succeeds, continue immediately to the next shared-TUN packet.

A full queue necessarily trades loss for isolation. Only the already-slow client
incurs that loss; its inner transport may retransmit. Other clients must not inherit
that client's delay or loss.

## 7. Lifecycle and concurrency

### 7.1 Creation and service ownership

Dispatchers are created lazily while `routeTun` is running. Their parent context is
the `routeTun` context, so server-device shutdown cancels all of them. The route
table tracks dispatcher workers with a `sync.WaitGroup` and has a dispatch-stopping
state guarded by the route-table lock. Once shutdown starts, no new dispatcher can
be added, preventing `WaitGroup.Add` from racing with the final `Wait`.

`routeTun` owns the final stop-and-wait operation. On exit it cancels all remaining
dispatchers, waits outside all route and membership locks, and only then completes
its existing queue cleanup. Individually deleted routes may already have removed
their dispatchers from the route map; the wait group still joins those canceled
workers.

### 7.2 Last-connection removal

When the last connection for a destination is removed, `deleteEmptyLocked` invokes
only a non-blocking dispatcher cancellation. It must never wait for the worker while
holding the route-table or membership lock.

Cancellation interrupts a worker blocked in buffered-queue admission through the
existing context-aware write path. The worker then exits its loop and performs a
final drain.

If the worker's own write failure removes its last route, the resulting cancellation
targets its own context without waiting for itself. This must remain non-blocking.

### 7.3 Route re-registration

Deleting a route and registering the same TUN IP again creates a new route entry and
a new lazy dispatcher. The old dispatcher is already canceled. Existing route-list
and member identity checks prevent stale writes from using or deleting the new
route.

### 7.4 Final drain

Dispatcher channels are never closed. Admission uses an `RWMutex`: producers hold a
read lock only for the non-blocking send; the exiting worker obtains the write lock
before draining. This joins in-flight admissions and prevents a send from landing
after the final drain. Every drained packet is released.

Cancellation may race with a ready channel send. Such a packet is either handled
with the canceled context or released by the final drain; it must never leak or be
written through a stale route.

## 8. Packet ownership

Packet ownership remains explicit:

- `routeTun` starts with its existing owning reference.
- Successful dispatcher admission acquires one dispatcher-owned reference;
  `routeTun` then releases its own reference.
- Failed or canceled admission acquires no dispatcher reference; `routeTun` releases
  its own reference.
- The worker releases the dispatcher reference after each route-write attempt.
- If the existing route writer admits the packet to a `bufferedTCP`, its current
  acquire/release contract remains unchanged.
- No-route, full-queue, write-failure, cancellation, and final-drain paths each
  release exactly the reference they own.

No packet copy or wire-format change is introduced.

## 9. Errors and diagnostics

Add a `dispatch_queue_full` drop reason to the existing bounded `datapathDrops`
classification. Expand its fixed-size reason arrays together with the reason enum;
do not introduce an unbounded metric-label map.

Queue-full drops are reported against the destination TUN IP through the server-TUN
device's existing drop collector. Existing aggregation and 30-second per-peer log
throttling apply. Queue-full admission does not close the connection or remove the
route.

Worker write errors preserve the existing `route_missing` and `all_routes_failed`
classification. Existing zero-progress fallback remains allowed; a partially written
frame is never replayed on another connection. Cancellation of dispatcher admission
does not evict a healthy or newly registered connection.

The worker's `route_dispatch` diagnostic stage is destination-scoped and exposes its
dispatcher queue depth while a write is active. The shared `routeTun` no longer
presents queue admission as a completed socket write. Existing sampler limits and
log throttling remain in force.

## 10. Integration test design

Add a multi-phase integration test in `pkg/tunnel` using the real `Router`,
`serverTransport.routeTun`, route writer, `bufferedTCP`, packet pool, and controlled
blocking connections. A blocking `net.Pipe` or loopback connection whose peer stops
reading provides deterministic backpressure without a real TUN or cluster.

### Phase 1: establish two clients

- Register clients A and B at different TUN IPs.
- Send one server-TUN packet to each and verify delivery on the corresponding
  connection.

### Phase 2: saturate B

- Stop reading B's peer so its socket write blocks.
- Continue sending B packets until the existing buffered connection queue and then
  the dispatcher queue cannot accept more work.
- Verify that drops are attributed to B as `dispatch_queue_full`; do not attribute
  them to A.

### Phase 3: prove A remains isolated

- While B is still blocked, send packets for A through the same `routeTun`.
- A must receive them within a short test deadline. The current synchronous
  implementation blocks on B and fails this phase.
- Verify per-destination FIFO order and confirm that `routeTun` continues accepting
  later work.

### Phase 4: quit and reconnect B

- Remove B's final route while its worker is blocked.
- Verify prompt cancellation, final drain, and release of all B-owned packet
  references.
- Verify A continues to receive traffic.
- Register a replacement connection for B at the same TUN IP and verify new packets
  arrive only on that connection. The old dispatcher must not write to or remove the
  replacement route.

### Phase 5: stop the shared service path

- Leave packets queued on multiple dispatchers and cancel `routeTun`.
- Verify all dispatcher workers are joined, all queued packet references are
  released, and no goroutine or channel cleanup hangs.

Focused tests may additionally cover no-route admission, exact full-queue behavior,
cancellation/admission races, drop-reason indexing, and final-drain reference counts.
They supplement rather than replace the multi-client integration scenario.

## 11. Documentation updates

The implementation commit updates:

- `docs/01-network-architecture.md`: server-TUN return-path dispatch and bounded
  slow-client drop behavior.
- `docs/18-gvisor-network-stack.md`: the new dispatcher component and queue ownership.
- `docs/48-shared-server-gvisor-stack.md`: strengthen the client-isolation section to
  include the formerly shared `routeTun` wait.

Do not mark the one-off external-apiserver incident as root-caused in
`docs/50-crossclient-throughput-diagnosis.md`. A later field reproduction with route
and diagnostic evidence may establish that separately.

## 12. Verification and acceptance

Run in this order:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/tunnel
go test ./pkg/...
make ut-compile
make ut-no-cluster
```

Run `make ut` before submitting when a real test cluster is available. CGO is
disabled in this environment, so no race-detector result is claimed.

Acceptance criteria:

1. With B's connection and both queues saturated, A's packets still pass through the
   shared server-TUN path within the integration-test deadline.
2. Sustained overload drops only B's packets and produces bounded, B-attributed
   `dispatch_queue_full` diagnostics.
3. Route removal, immediate same-IP reconnection, and service shutdown do not allow
   stale writes, stale route deletion, packet-reference leaks, or worker leaks.
4. Existing route fallback, per-client gVisor output, framing, and packet ownership
   tests remain green.
5. No CLI, wire-protocol, or outer-TCP configuration behavior changes.

These criteria establish removal of the confirmed shared-`routeTun` coupling. They
do not establish that the original one-off external-apiserver `dial tcp` timeout has
been reproduced or conclusively explained.
