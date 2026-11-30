# Tunnel Resource Diagnostics and Static Budgets Design

> Date: 2026-11-30
> Base: `perf/sized-datagram-read` at `9e54ce15a`
> Status: approved for specification review
> Scope: P1 — reproducible diagnostics and static server-side resource guardrails

## 1. Context and Evidence

A historical incident was reported in which the local CLI reached 100% CPU and
the server subsequently ran out of memory. The triggering workload, exact
versions, and precise OOMKilled process are no longer known. The incident is
therefore treated as an intermittent, not-currently-reproducible resource
failure. CPU saturation and memory growth are not assumed to have one root
cause.

The current tunnel already has important bounds:

- packet queues have a 256-packet capacity;
- tunnel packet buffers use 4 KiB, 16 KiB, or 64 KiB classes;
- per-client gVisor stacks and output loops isolate blocking at route metadata
  boundaries;
- reconnect, grace, queue drain, and packet reference ownership are explicit;
- datapath diagnostics report stalled stages, queue depths, selected gVisor
  counters, and bounded drop summaries.

These bounds do not provide a common byte budget across queues and clients.
gVisor connection state is also outside the tunnel packet queues. Existing
stall diagnostics do not replace CPU, heap, and goroutine profiles.

The chosen direction combines evidence gathering with conservative protection.
A later P2 project will add dynamic scheduling and a production management
plane. P1 establishes the account model, measurements, and static guardrails
without also rewriting scheduling.

## 2. Goals

1. Provide repeatable client/server profiling for idle, reconnect, normal,
   single-client flood, and unequal multi-client workloads.
2. Bound tunnel-owned admitted packet bytes globally and per client on the
   server.
3. Preserve existing blocking backpressure below overload thresholds.
4. Shed data from an over-budget client, recover with hysteresis, and leave
   heartbeat control frames outside business-budget shedding.
5. Demonstrate that one flooding client cannot prevent another normal client
   from connecting and transferring data.
6. Keep root-cause CPU or leak fixes separate from generic guardrails.

## 3. Non-goals and Limits

- No promise to reproduce the historical incident. A test run that does not
  reproduce it must say so explicitly.
- No dynamic rate scheduler, weighted fair queue, or adaptive policy in P1.
- No production HTTP, metrics, or pprof listener in P1.
- No CLI parameter, wire framing, heartbeat, route registration, or RPC change.
- No client-side resource budget in P1; the CLI is profiled and any confirmed
  CPU defect is fixed independently.
- No claim that gVisor internals, socket buffers, TUN read scratch, or all Go
  runtime allocations are exactly charged to the tunnel budget.
- No defense against deliberately hostile connection floods or source-IP
  spoofing. The guardrail targets workload-driven resource exhaustion.
- No universal guarantee against every possible process OOM. Total-process
  memory behavior is verified separately from the exact tunnel accounting.

## 4. Architecture and Ownership

```text
Test-only ScenarioHarness
├── real tunnel, framing, writers, gVisor endpoints, and reconnect lifecycle
├── independent client and server helper processes for stress/profile runs
└── ProfileRecorder
    ├── CPU profiles
    ├── heap profiles
    ├── goroutine profiles
    └── correlated datapath, gVisor, and drop logs

Server production path
└── ResourceController (service-owned through peerRegistry)
    ├── global byte account
    ├── per-client accounts keyed by TUN IP
    ├── atomic admission and final-release refunds
    ├── high-water shedding and low-water recovery
    └── bounded overload reports through existing datapath diagnostics
```

`ResourceController` does not own packet queues, connections, gVisor stacks, or
their worker lifetimes. `peerRegistry` continues to own peers and service
lifetime. The controller supplies admission and accounting only.

Accounts are created on valid client data/route association; creating an
account does not require creating a gVisor stack. Direct client-to-client
traffic therefore does not pay for an unnecessary stack.

The P2 project will reuse this controller and its measurements. It will not
introduce a second packet-ownership or byte-accounting model.

## 5. Packet Budget Contract

### 5.1 Charge representation

A charge represents the actual retained tunnel buffer allocation, using
`len(packet.data)`, not only the IP payload length. This includes the selected
4/16/64 KiB class and framing headroom. Standalone oversized storage, where
allowed by existing packet rules, is charged by its actual retained length.

A packet carries at most one business-budget charge. The charge references its
client account and the global account. Packet construction resets charge
metadata, and final release clears it before packet metadata returns to its
pool.

### 5.2 Ownership invariant

The lifecycle is:

```text
packet construction
→ budget admission succeeds and attaches one charge
→ existing route/queue/gVisor processing
→ optional reference sharing under existing rules
→ final release
→ exactly one client and global refund
```

Moving a packet between queues does not change its charge. Additional packet
references do not add charges. Releasing a packet that never acquired a charge
does not refund anything. A final release must neither refund twice nor
underflow an account.

Admission reserves bytes before attaching the charge. If any later step fails,
the existing release path returns the reservation. If admission fails, the
packet is released without being admitted to a new queue.

### 5.3 Server ingress: client to server

The framed reader completes a packet and the existing server path validates it
and parses its source TUN IP. Before new route, gVisor, direct-route, or bridge
work, the source client's account and the global account reserve the packet's
actual buffer length.

The already-allocated read scratch for the current frame is not retroactively
described as budget-free memory: it is outside the admitted-packet budget and
is included in whole-process measurements. The budget limits admitted live
packets, not every transient allocation needed to classify a frame.

Control frames are handled by the existing control-connection path and do not
enter business-budget shedding. As today, a shared outer transport can still
prevent heartbeat progress.

### 5.4 gVisor output: cluster to client

The owning `clientStack` identifies the responsible client. After existing
oversize validation and before allocating the tunnel copy, the output path
reserves the exact size-class allocation that `copyPacketToPool` will retain.

On admission failure, the source `stack.PacketBuffer` is decremented exactly
once and no tunnel packet is constructed. On later failure, normal packet
release refunds the reservation.

### 5.5 Direct client-to-client routing

A directly routed packet retains its source-client charge while pinned in the
destination connection's writer queue. The client responsible for the flood
therefore retains the cost across routing and queue ownership transfers.

### 5.6 Server TUN-origin output

Packets read from the server TUN and routed to a client use the destination
client's account before admission to the existing server outbound queues.
Traffic without a valid client route follows existing route-missing behavior
and does not create an unbounded anonymous account.

Together, ingress, gVisor output, direct routing, and server TUN-origin output
cover the tunnel-owned business packet paths; control-only payloads remain
separate.

## 6. Admission and Overload Policy

Each client account and the global account has a high-water and a low-water
threshold.

1. Below high water, existing queue behavior is unchanged. A temporarily full
   channel still applies blocking, cancellable backpressure.
2. If admitting a packet would exceed high water, that packet is dropped and
   the account enters shedding state.
3. While shedding, new data admissions for that account are dropped. Already
   queued packets are drained normally; overload handling does not flush or
   reorder live queues.
4. When outstanding bytes fall to or below low water, the account leaves
   shedding state and resumes normal admission.
5. Global shedding is the final aggregate safeguard. Control frames do not use
   the business data budget.

The per-client high-water value must be low enough relative to the global
value that a single client reaches its own limit before consuming the global
budget. Aggregate overload may temporarily affect all data clients through
global shedding; the single-flooder acceptance test must show that this does
not happen in the one-bad-client scenario.

Admission uses atomic reservation with rollback on failure, not an unlocked
check followed by addition. Neither client nor global admitted-byte counters
may exceed their high-water value under concurrent producers. The hot path
must not introduce a global mutex, socket I/O under a lock, or per-packet log
formatting.

## 7. Account Lifetime

A client account survives data-connection reconnects and uses the same TUN IP
identity as the peer.

When peer grace expires:

- an account with zero outstanding bytes is removed;
- an account with outstanding bytes becomes retiring and remains reachable by
  TUN IP until its charges drain;
- a reconnect for the same TUN IP reactivates the retiring account rather than
  creating a second independent allowance;
- a zero-charge retiring account can subsequently be reclaimed.

This prevents a reconnect or overlapping old/new packet generation from
resetting the per-client allowance. Account reclamation does not cancel a peer,
close a connection, or change the existing 180-second stack grace policy.

## 8. Diagnostics and Profiling

### 8.1 Production diagnostics

Extend the existing bounded drop reporting with at least:

- `budget_client`;
- `budget_global`.

Overload reports include current and peak charged bytes, high/low-water state,
and recovery transitions. They use the existing sampled, rate-limited,
bounded-cardinality model. Per-peer overflow remains aggregated rather than
creating unbounded log labels.

These diagnostics complement `datapath_stall` and native gVisor statistics;
they do not change heartbeat health or trigger reconnects.

### 8.2 Test-only profiles

The stress harness runs client and server roles in independent helper
processes so their CPU and heap profiles are not mixed. Each scenario records:

- CPU profile;
- heap profile;
- goroutine profile;
- scenario identity and timestamps;
- existing datapath/gVisor/drop output;
- throughput, allocation bytes, and drop counts where applicable.

No production listener is added. Short deterministic integration tests remain
in the normal no-cluster suite; long stress/profile runs are explicitly
invoked. Real-cluster scenarios remain behind the `integration` build tag.

A confirmed CPU spin, reconnect-loop defect, or object leak receives a focused
regression test and a separate fix. The budget mechanism must not be described
as the root-cause fix for such a defect.

## 9. Test Matrix

Default integration tests wire together real tunnel, framing, buffered writer,
route, gVisor endpoint, and lifecycle components. They use explicit small test
budgets and multi-phase scenarios rather than isolated accounting-function
checks.

| Scenario | Required assertions |
|---|---|
| Idle and repeated reconnect | No sustained CPU spin; settled goroutine/heap measurements do not grow monotonically |
| Single client, mixed frame sizes | Charges use actual buffer classes; client budget is not exceeded; `budget_client` is reported |
| One flooding client plus normal clients | Only the flooder sheds; normal clients connect and transfer; global shedding is not triggered |
| Aggregate multi-client overload | Global admitted bytes remain bounded; `budget_global` is reported; recovery follows load removal |
| Reconnect during shedding | The same TUN IP cannot reset or multiply its allowance |
| Old packets plus reconnect grace | Retiring accounts are reactivated or reclaimed correctly; no dual-generation budget bypass |
| Cancellation/close with full queues | Every reference reaches final release once; all outstanding charges return to zero after owner joins |
| Shared references and queue transfers | One allocation has one charge and one refund, independent of reference count and queue moves |
| gVisor output rejection | Source PacketBuffer DecRef occurs exactly once; no tunnel allocation on rejected output |
| Server TUN-origin packets | Destination accounting and route-missing behavior are preserved |
| Normal cross-client and cluster traffic | Existing behavior and throughput baselines are preserved |
| Concurrent admission/release | No counter overshoot, underflow, double refund, or stale charge metadata |

Default tests assert deterministic accounting and lifecycle outcomes. RSS is
not asserted as an exact allocation counter. Stress tests additionally check
that whole-process memory reaches a plateau over repeated load/cooldown cycles
and that heap/goroutine measurements do not grow monotonically.

Benchmarks compare against the pre-change baseline and report throughput, CPU,
allocation bytes, and drops. The existing cross-client and cluster paths are
both covered.

## 10. Threshold Selection

Production thresholds are selected from measurements, not arbitrary constants
in this specification:

1. Capture normal burst and steady-state charged-byte baselines for relevant
   packet-size distributions and client counts.
2. Set client high water above legitimate bursts but low enough to trigger
   before one client can exhaust the global allowance.
3. Set global high water with explicit headroom for gVisor state, sockets, Go
   runtime overhead, and other traffic-manager allocations.
4. Set low water below high water with enough separation to prevent rapid
   shedding/recovery oscillation, then validate it under sustained load.
5. Document the selected values and supporting measurements in the enforcement
   change.

Diagnostic and accounting infrastructure may land before enforcement. The
production enforcement change is not complete until measured production values
and their rationale are recorded. Tests always inject explicit budgets rather
than depending on production defaults.

## 11. Acceptance Criteria

1. Admitted client and global byte counters never exceed their configured high
   water under concurrent admission.
2. Cancellation, close, reconnect, queue drain, and gVisor rejection leave no
   stale charges after owned work joins.
3. A single flooding client is limited without blocking a normal client or
   triggering global shedding.
4. Aggregate overload is bounded and recovers without reconnecting every
   client or flushing healthy queued data.
5. Whole-process server memory reaches a plateau in repeated stress cycles;
   exact accounting alone is not accepted as proof of OOM protection.
6. Profiles identify CPU hot paths and principal heap retention sites. Any
   non-reproduction is reported plainly.
7. Existing normal-load benchmarks show no statistically significant
   throughput regression.
8. The following pass:

   ```bash
   go build ./...
   go vet ./pkg/...
   go test ./pkg/...
   make ut-compile
   ```

9. The full cluster suite runs before submission, with real-TUN tests on demand
   according to the repository workflow.

## 12. Delivery, Documentation, and Rollback

Deliver P1 as separately reviewable logical changes:

1. characterization scenarios, helper-process profiles, and baselines;
2. packet/account ownership and accounting, initially without enforcement;
3. measured static enforcement, overload reporting, and recovery;
4. any evidence-backed root-cause fix, each with its own regression coverage.

Update `docs/18-gvisor-network-stack.md`,
`docs/48-shared-server-gvisor-stack.md`, and
`docs/50-crossclient-throughput-diagnosis.md` to describe the accounting
boundary, overload behavior, profiling procedure, and non-covered memory.

Accounting and enforcement remain separately revertable. A rollback of
enforcement must not break packet ownership or leave stale charge metadata.
A rollback of accounting must remove its packet metadata and all call sites as
one logical unit.

## 13. Relationship to P2

P2 is a separate specification, plan, and implementation cycle. It may add:

- weighted or rate-based client scheduling;
- sustained-congestion adaptation with hysteresis;
- bounded production metrics;
- an explicitly enabled, loopback-only profiling management surface;
- scheduler-specific CPU, latency, fairness, and throughput acceptance tests.

P2 depends on P1's account identity, byte ownership, baselines, and stress
harness. None of those P2 features is silently included in P1.
