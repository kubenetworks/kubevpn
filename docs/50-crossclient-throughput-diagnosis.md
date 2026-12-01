# Cross-Client (A→B) Throughput Diagnosis

> The original path, bottleneck measurements and direct-injection results below are
> historical evidence. They are not benchmarks of the current batching implementation.
> Results in the historical sections, including the batching medians, were measured
> **before the single-data-slot default**. Their values are unchanged. The separate
> 2026-10-30 section below records a new matched comparison on the single-slot topology.

## Current source navigation

Historical commands and measured tables below retain their original package paths and
results. After extraction, the benchmark fixture is `pkg/tunnel/xclient_throughput_test.go`;
`client.go`, `slot.go`/`attempt.go`, `client_stack.go`, `server_endpoint.go` and `route.go`
(all under `pkg/tunnel`) implement dispatch, joined connection attempts, direct injection
and `Router` routing. Stack construction is in `pkg/tunnel/internal/netstack/stack.go`.
Packet batching is in `pkg/tunnel/batch.go`; shared socket batching is in
`pkg/internal/wire/batch.go`. No performance gain or rerun is claimed for this package move.

Current-package equivalents (not executed in this documentation pass):

```sh
go test ./pkg/tunnel -run '^$' -bench BenchmarkCrossClientThroughput -benchmem -benchtime=2s -count=2
go test ./pkg/tunnel -run '^$' -bench 'Benchmark(SlotBatchActivity|RoutePacketSingleMember|PumpTunBatchReuse)$' -benchmem -benchtime=2s -count=5
go test ./pkg/tunnel -run '^$' -bench 'BenchmarkCrossClient(Modes|MixedModes)$' -benchmem -benchtime=2s -count=5
```

The `pkg/tun` adapter benchmark command is unchanged. Current runs are not reproductions
of the historical commits unless the same historical implementation/fixtures are checked out.

## Symptom

Two kubevpn clients; client **A** accessing a service on client **B**'s machine (A → B's TUN IP)
is **slow**, and it is slow on **both** data-plane transports:

- `kubectl port-forward` (SPDY/WebSocket via the API server)
- the SSH data-plane bypass (`--ssh-addr` → ClusterIP, see [49](49-ssh-dataplane-bypass.md))

Increasing API-server bandwidth does not help.

## Why "both transports are slow" is the key clue

The SSH bypass has proper TCP window scaling and no SPDY/API-server proxy in the path. If it were
a transport-bandwidth problem, SSH would be fast. Since **both** are slow, the bottleneck is in
the stage the two modes **share** — the cross-client path itself, not the transport.

## The cross-client data path (A→B)

```
A: app → kernel TCP → TUN → routeOutbound → tunInbound
   → runConnPool: A's single data slot (client.go)
   → connSlot.writeToConn → transport(SPDY|SSH) → TM:10801
TM: readFromTCPConnWriteToEndpoint → AddRoute(A); HasRoute(B)?
   → RouteHub.WriteToRoutePacket(B)  (hairpin, raw forward — NOT injected into TM's stack)
   → transport → B
B: connSlot.readFromConn (conn_slot.go)
   → trySendToSlot(interClientInbound)  ← DROP-IF-FULL, non-blocking
   → handleGvisorPacket: ONE shared inter-client gvisor stack (gvisor_local_tcp_handler.go)
     → NewLocalStack (userspace TCP, buffers capped ≤4MB, gvisor_stack.go)
     → LocalTCPForwarder → dial B's 127.0.0.1:<port>
Reply (ACKs): B localhost → B's stack → tunInbound → B's pool → TM → WriteToRoute(A) → A
```

Two structural properties of B's receive side stand out:

1. **The inter-client receive channel is drop-if-full (no backpressure).** `connSlot.readFromConn`
   hands inbound cross-client packets to the shared stack via `trySendToSlot` — if the channel is
   full it **silently drops** the packet. This is asymmetric with the OUTBOUND path
   (`runConnPool`), which deliberately **blocks** to apply TCP backpressure and avoid drops. A
   dropped in-order TCP segment forces the sender A into retransmit/RTO.
2. **All cross-client flows funnel through ONE shared inter-client gvisor stack** on B (a single
   `interClientInbound` channel, one `handleGvisorPacket`). Concurrency cannot widen it.

## Historical measurement (in-process, no cluster, no TUN, no root)

`pkg/core/xclient_throughput_test.go` (`BenchmarkCrossClientThroughput`) wires the real data plane
end-to-end over a clean loopback transport: originator stack A → real `tunDevice` + connection pool
→ tunnel server (RouteHub + `GvisorLocalTCPHandler`) → registered client B → B's inter-client
stack → loopback sink. It compares **A→B (crossclient)** vs **A→cluster** at 1 and 8 flows, on the
**same** transport, and reports the `InterClientDrops` delta.

Run:

```
go test ./pkg/core/ -run '^$' -bench BenchmarkCrossClientThroughput -benchmem -benchtime=2s -count=2
```

Representative results (arm64, clean loopback — transport identical for both columns):

| Path | flows=1 | flows=8 | drops @ f=8 |
|---|---|---|---|
| **A→B (crossclient)** | ~160–180 MB/s | **~73–106 MB/s (drops as concurrency rises)** | **~2900** |
| A→cluster | ~245–255 MB/s | ~348–368 MB/s (scales up) | **0** |

Findings:

- **Cross-client is ~30–45% slower at a single flow, on identical transport** → the gap is
  intrinsic to the cross-client stage, not the transport. This is exactly why *both* port-forward
  and SSH are slow.
- **Cross-client gets *worse* with concurrency (180→~90 MB/s) while cluster scales up
  (255→~360 MB/s).** The single shared inter-client stack + drop-if-full channel is a
  serialization + loss point that concurrency only aggravates.
- **`InterClientDrops` grows from ~100–300 (1 flow) to ~2900 (8 flows); cluster is always 0.**
  The receive side is losing packets — silent TCP segment loss that triggers retransmit/RTO.

> Note: a faithful high-RTT / BDP dimension is **not** modeled in the benchmark. `shapedConn`
> adds a uniform per-read sleep that penalizes a single flow far beyond a real RTT and collapses
> both paths equally (a modeling artifact). Real-RTT throughput belongs in the CI e2e job.

## Ranked bottlenecks (from the measured data)

1. **Receive-side drop-if-full on B (`conn_slot.go`, `trySendToSlot(interClientInbound)`)** —
   confirmed active loss (`InterClientDrops`), grows with load, absent on the cluster path.
   Asymmetric with the blocking-backpressure send path. Prime suspect.
2. **Single shared inter-client gvisor stack on B** — one stack/one channel for all cross-client
   flows; does not scale with concurrency (throughput drops as flows rise). Serialization point.
3. **Single-flow single data slot** — a single flow cannot use connection
   parallelism; on port-forward the data and control conns share one SPDY connection anyway. (Contributor, not the
   dominant term in these clean-loopback numbers.)
4. **gvisor userspace TCP window cap (≤4MB)** vs the multi-hop BDP of a real A↔TM↔B path — to be
   quantified in the CI e2e (real RTT), not visible on loopback.

## Fix applied — direct injection (bottleneck #1)

The receive path was rebuilt to **mirror the server's cluster path**. The server
(`readFromTCPConnWriteToEndpoint`, gvisor_tun_endpoint.go) reads a packet and calls
`cs.endpoint.InjectInbound` **directly** — no intermediate queue, flow-controlled by TCP's receive
window. B's inter-client path instead pushed onto a bounded Go channel with drop-if-full.

Change (`pkg/core`):

- New `interClientStack` type (`gvisor_local_tcp_handler.go`): owns the shared inter-client gvisor
  stack + endpoint + output pump, and exposes `InjectIP(ip)` which calls `endpoint.InjectInbound`.
- `conn_slot.go` `readFromConn`: for `packetTypeToGvisor`, calls `s.interClient.InjectIP(ip)`
  directly (then returns the buffer to the pool) instead of `trySendToSlot(interClientInbound)`.
- `tun_client.go`: the `interClientInbound` channel and the `client-gvisor-inter` routine are gone;
  `runConnPool` creates the shared `interClientStack` before its slots and hands each slot a
  reference.
- The diagnostic `InterClientDrops` counter (`datapath_stats.go`) is removed — the drop path it
  measured no longer exists; flow control is now TCP's receive window.

Why this helps liveness: `InjectInbound` delivers synchronously only up to the transport
layer (the localhost `io.Copy` runs in the forwarder's own goroutines), removing the intermediate
blocking-send hazard from the slot's reader. That matters because the periodic heartbeat's echo
*reply* is routed back over a **data** conn (see `handleControlConn`), so a stalled data-slot reader
can starve the liveness watchdog. This is not an absolute guarantee against stack, data-conn or
shared outer-transport stalls.

### Verified (same in-process benchmark, arm64, clean loopback)

| Path | flows=1 | flows=8 |
|---|---|---|
| A→B **before** | ~160–180 MB/s | **~73–106 MB/s (regressed with concurrency)** |
| A→B **after** | ~110–226 MB/s | **~210–243 MB/s (scales up)** |
| A→cluster | ~180–226 MB/s | ~366–379 MB/s |

The pathological "more concurrency → lower throughput" is gone; cross-client now scales up with
load and all bytes arrive (no silent loss). Per-op allocations also dropped (~946→~500: the
intermediate channel + per-packet `Packet` are gone). The residual gap to the cluster path at 8
flows is the inherent extra hop (B's single shared stack + the return through B's pool) — bottleneck
#2/#3, far milder than the drop-induced collapse.

## Second finding — per-packet logging (the dominant real-world cost)

After the direct-injection fix was deployed to two real clients (interA/interB), throughput was
still poor. Their daemon logs (`root_daemon.log`) rotated 100MB every few minutes; a 200k-line
sample was **~99.9% per-packet log lines** — 2–4 lines per packet in the data-plane hot path
(`packet.go` `logIPPacket`, gvisor `sniffer.go`, `gvisor_local_tun_endpoint.go`). Every packet was
being formatted and written to the log synchronously.

Root cause:

1. The daemon's per-RPC logger recorded the file at Debug **regardless of `--debug`** (the old
   "file is a full record" design), so `logIPPacket`, gated on `IsDebugEnabled(ctx)`, fired for
   every packet in the daemon.
2. gvisor's `sniffer.LogPackets` defaults to **1** and was never disabled, so every
   `sniffer.NewWithPrefix`-wrapped stack and every bare `sniffer.LogPacket` call logged every packet
   (gvisor glog Info → the always-Debug plog target; lowering plog to Info would not stop Info).

Per-packet tracing is a hot-path cost that must follow the connection's actual `--debug` intent.

### Fix — per-packet logging follows the connection's req.Level

Instead of a separate packet-logging switch, the daemon's per-RPC logger level was changed to
**`req.Level`** (see docs/13), so a non-`--debug` connection's whole footprint — file, stream,
per-packet, and background data-plane tasks (they run on that logger's ctx) — records nothing at
Debug. Per-packet logging then follows naturally, per connection:

- `pkg/daemon/action/writer.go` `newServerStreamLogger`: logger level = `streamLevel` (req.Level),
  not forced `DebugLevel`.
- `packet.go` `logIPPacket`: gated on `IsDebugEnabled(ctx)` (the session ctx now reflects req.Level).
- gvisor's built-in sniffer (which writes straight to the file via glog, bypassing the per-RPC
  level) is made per-ctx too: `sniffLink(ctx, ep, prefix)` only wraps a stack with a sniffer when
  `IsDebugEnabled(ctx)`, and `logStackPacket(ctx, …)` gates the bare `sniffer.LogPacket` calls.
  `sniffer.LogPackets` stays at its default 1 (these ctx-gates are the real switch now).
- The client stacks take the session ctx (req.Level); the traffic-manager pod's stacks take the
  server ctx (`config.Debug`). The interim `AcquirePacketLogging` reference-counted switch was
  removed.

Effect: without `--debug`, per-packet logging is fully off and the hot path pays only the
`IsDebugEnabled` check. With `connect --debug`, that connection logs packets (file + stream); other
concurrent non-debug connections stay silent.

## Current implementation — bounded batching

The default now uses **one data `connSlot` plus one independent control slot**. Data dispatch
goes directly to slot 0 without slot-selection parsing/hashing; `connSlot` lifecycle, queues,
deadlines and batching remain, and business flows still run concurrently. There is no
pool-size setting or override.

Heartbeat requests bypass the business queue through a separate queue/conn to the **same TCP
forwarding endpoint 10801**, not xDS 9002. Replies use `tunnel.Router`'s first-writable registered data
conn with fallback, not per-flow load balancing. There is one registered data conn per client
address in steady state; control is excluded. The outer SSH/port-forward TCP transport remains
shared, so separation is not an absolute liveness guarantee. Shared gvisor session state and
grace retention do not depend on four slots. No new throughput claim accompanies this default.

TCP writers and the TUN write path now drain only immediately available queued packets,
without a batching timer: at most **32 frames / 64 KiB** per batch (a single legal maximum
framed TCP packet may occupy **65,537 bytes**). `pkg/internal/wire/batch.go` uses `net.Buffers`/writev for
raw `*net.TCPConn`; TLS/wrapped connections use a reusable bounded aggregate buffer rather
than one TLS write per frame. Partial writes continue only on the same connection, never
replay a partial frame after reconnect. `batchDevice.WritePackets` normalizes the platform
contract (Linux reports bytes, other platforms packet counts) and handles device batch limits.
Serving routines join before final queue drain, so pooled packets are not stranded by late
producers. No wire-format, CLI, protobuf or dependency change is needed.

### Historical local verification after batching (before single-slot default)

Measured on Apple M4, darwin/arm64, Go 1.26.3, CGO disabled, using the same
`BenchmarkCrossClientThroughput` command (`-benchtime=2s -count=3`) before and after
implementation, with no concurrent test/build workload. Values below are medians of three
runs in MB/s, not predictions for SSH, port-forward, or WAN throughput:

| Path | Flows | Baseline | After |
|---|---:|---:|---:|
| A→B | 1 | 21.10 | 69.65 |
| A→B | 8 | 22.74 | 49.94 |
| A→cluster | 1 | 42.42 | 133.68 |
| A→cluster | 8 | 36.82 | 95.34 |

Single-flow post-change results varied substantially (A→B: 64.74–127.33 MB/s;
A→cluster: 131.88–311.72 MB/s). These clean-loopback measurements support reduced
per-packet I/O overhead, but do not isolate every change or establish a production speedup.
Mixed interactive/bulk latency has no pre-change baseline; real RTT/loss and native TUN
performance remain unverified.

## 2026-10-30: WireGuard-inspired changes on the single-slot topology

This is a new comparison, not an extension of the old four-slot numbers above. Baseline
production tree: `801ef8f1b1c4606f069d78b428485b35b9e68cb0` (the disconnection-stability
increment). Identical benchmark fixtures were added before implementation and frozen as
`599b494cc3db1b809d24e42c7af748dd5543d763`. The measured final implementation is
`f74aa892e1e5353814de21ec855ac978624b7592`; subsequent changes only finalize documentation.

Environment: Apple M4, darwin/arm64, Go 1.26.3, CGO disabled. Before and after each use
five sequential 2-second samples, without competing test/build workloads. New
`BenchmarkCrossClientModes` / `BenchmarkCrossClientMixedModes` vary actual loopback TCP
versus real TLS and stats off/on. They use one data slot plus the control connection;
application flow count is separate. Fixture-owned workers and sockets are joined before
subsequent runs. No per-read delay is interpreted as WAN RTT.

Commands for the matched matrices:

```sh
go test ./pkg/core -run '^$' -bench 'Benchmark(SlotBatchActivity|RoutePacketSingleMember|PumpTunBatchReuse)$' -benchmem -benchtime=2s -count=5
go test ./pkg/tun -run '^$' -bench '^BenchmarkBatchDeviceReadPackets$' -benchmem -benchtime=2s -count=5
go test ./pkg/core -run '^$' -bench 'BenchmarkCrossClient(Modes|MixedModes)$' -benchmem -benchtime=2s -count=5
```

### End-to-end loopback results with stats enabled

Throughput is measured until the sink receives the submitted bytes. MB/s below are
medians; brackets show the minimum and maximum of the five samples.

| Transport | Path | Flows | Before MB/s [range] | After MB/s [range] |
|---|---|---:|---:|---:|
| TCP | A→B | 1 | 115.35 [108.71–125.87] | 122.63 [118.53–127.54] |
| TCP | A→B | 8 | 101.86 [97.36–105.31] | 106.12 [101.59–117.96] |
| TCP | A→cluster | 1 | 137.23 [127.28–140.84] | 137.24 [135.57–139.42] |
| TCP | A→cluster | 8 | 121.75 [112.59–128.62] | 126.72 [119.75–140.24] |
| TLS | A→B | 1 | 172.45 [168.92–180.47] | 179.24 [178.06–189.02] |
| TLS | A→B | 8 | 175.01 [170.12–184.87] | 176.86 [171.39–183.92] |
| TLS | A→cluster | 1 | 231.94 [227.77–237.36] | 236.80 [228.86–249.13] |
| TLS | A→cluster | 8 | 218.71 [217.83–221.80] | 225.48 [218.38–230.26] |

Most ranges overlap. These samples show modest median changes, not a statistically
established or universal throughput improvement. TCP/TLS differences include batching
and scheduler interactions; they do not establish that encryption makes production faster.
The harness does not use a real TUN, SSH, Kubernetes port-forward, or WAN connection.
In particular, these results cannot measure the Linux native-read copy removal.

### Mixed interactive/bulk latency

Seven bulk flows compete with a serialized 64-byte request/echo flow. Bulk workers start
at the measurement boundary; the ending receive count is captured before sample sorting.
Values are medians of each run's measured percentile or bulk rate, not percentiles pooled
across all runs.

| Transport, stats on | Bulk MB/s before → after | Request p99 ms before → after |
|---|---:|---:|
| TCP | 99.35 → 106.50 | 60.544 → 53.939 |
| TLS | 180.60 → 188.20 | 44.636 → 47.705 |

TLS p99 increased in this sample; do not claim latency improved across all modes. Request
counts and background bulk work vary with throughput, so mixed-workload allocs/op are not
a fixed-data-volume comparison.

### Mechanisms isolated from end-to-end throughput

- **Single-member route:** synchronous ownership-transfer fixture median 71.24→61.64 ns/op,
  56→48 B/op and 2→1 allocations. TCP/TLS route delivery also removes one allocation,
  but transport overhead dominates. This is not allocation-free routing.
- **Retained pump buffers:** fake batch-size-128 TUN producing one 64-byte packet per read
  improves 3363→190.2 ns/op and 129→2 allocations/read. It avoids recycling 127 unused
  buffers each iteration. Full batches and batch-size-1 do not have that benefit; this is
  a pump model, not a 17-fold real-network throughput claim.
- **Batch statistics:** deterministic TCP/TLS tests prove one activity clock/lock update
  per completed batch, with unchanged complete-prefix accounting and heartbeat health.
  The final slot microbenchmark did **not** demonstrate a speedup: stats-on modes had
  median ns/op increases of approximately 2–9% versus the earlier baseline. Short paired
  before/after overlay reruns did not consistently reproduce the TCP differences, while
  TLS burst results remained variable, including one slower after sample. These checks
  neither establish a causal regression nor justify a performance-improvement claim.
- **Linux direct-read algorithm:** a separate fake-device scratch/direct comparison
  (2 seconds × 5) at 128 packets × 1500 bytes measured 11981→5168 ns/op, both with zero
  steady-state allocations. It bypasses native qualification and excludes kernel I/O;
  removing 192000 adapter-copy bytes per operation is algorithm accounting, not an
  instrumented copy counter. The frozen ordinary adapter benchmark remains scratch-only
  for its nonnative fake device.

Linux's extra backing capacity has a real memory cost: the host allocation model rounds
65538 bytes to 73728, adding 8 KiB per distinct pooled allocation, while a qualified
128-slot direct reader avoids 9 MiB of adapter scratch. Net memory can increase with many
queued buffers; see [22-tun-device.md](22-tun-device.md#45-memory-trade-off-host-allocation-model).
No native Linux/Windows runtime, privileged TUN, race-detector, or WAN performance result
is claimed. Event shutdown and retry pacing are validated by deterministic lifecycle
regressions, not by throughput numbers.

## Package-refactor verification (2026-11)

The package refactor compared the preserved pre-refactor working tree with the new
`tunnel` package using the same TCP/TLS fixtures, Go 1.26.3 darwin/arm64, CGO disabled,
and five sequential two-second samples. These are separate runs from the October
comparison above; the original working tree already contained its optimizations.

Selected stats-enabled medians:

| Path | Before | After |
|---|---:|---:|
| TCP A→B, 1 flow (MB/s) | 81.37 | 81.77 |
| TCP A→B, 8 flows (MB/s) | 53.67 | 52.60 |
| TLS A→B, 1 flow (MB/s) | 173.40 | 182.14 |
| TLS A→B, 8 flows (MB/s) | 131.53 | 131.89 |
| TCP mixed request p99 (ms) | 85.252 | 84.427 |
| TLS mixed request p99 (ms) | 45.130 | 43.466 |
| TLS mixed bulk (MB/s) | 139.20 | 131.10 |

The before runs encountered a separate workspace's build activity. Most sample
ranges overlap, and the mixed TLS bulk median fell despite a lower request p99.
These measurements do not establish a speedup or prove the absence of every
performance regression. The isolated slot, route and TUN-pump fixtures retained
their allocation counts after the ownership/package changes. No real TUN, WAN,
SSH or Kubernetes port-forward performance conclusion follows from these runs.

## 2026-11-03: ICMP intermittent 20–30 s stalls — outer-TCP RTO head-of-line blocking

Field report (macOS client, root daemon, cross-client `ping` to a peer's TUN IP):
`ping` intermittently takes 20–30+ seconds and then recovers on its own, without any
reconnect in between. The same period shows `gvisor_stats` warnings from the
`client_interclient` stack with `tcp_retransmits_delta=1`, occasional
`tcp_timeouts_delta=1`, and — the decisive field — `outbound_queue_depth=0`.

### Signature

`outbound_queue_depth=0` says the inter-client stack's output pump is fully drained:
the userland queues (slot inbound, `tunInbound`, gvisor endpoint) are empty. The stall
is not in our queues. It sits in the kernel TCP of the single outer transport
(`ConnPoolSize = 1`, `pkg/tunnel/client.go`): every IP packet — ICMP echo included — is
framed and multiplexed over one TCP connection (kubectl port-forward / SSH channel).
Kernel TCP delivers in order, so one lost segment anywhere on that path head-of-line
blocks every frame behind it until an RTO retransmit succeeds, and the exponential RTO
backoff (1→2→4→8→16→32 s) produces exactly the observed 20–30 s self-recovering stalls.
The `tcp_retransmits_delta`/`tcp_timeouts_delta` in the warning are the *inner* gvisor
TCP counters of one cross-client flow entering RTO — the consequence of the same outer
loss, not an independent fault.

### Rejected mitigations (and why)

- **ICMP priority lane in the slot queue**: queue depth is 0; prioritizing packets that
  are not queued does nothing. The HOL is downstream in kernel RTO.
- **Restoring multiple data slots**: 83048c4e established that all slots dial through
  the same outer transport (one SSH TCP connection / shared forward path), so multiple
  slots share one loss domain and do not diversify the loss. Five-tuple dispatch
  survives only as a nil-stats test override.
- **Faster stall detection / shorter watchdog budget**: recovery is ultimately gated by
  the kernel RTO on the same transport; earlier reconnects add churn (tearing down
  in-flight cross-client TCP flows) without shortening the stall.

### Follow-up directions

- **R2 — heartbeat echo replies on the control connection: implemented.**
  `gvisorTCPHandler.handleControlConn` now answers ICMP echo requests inline on the
  control conn itself (`synthesizeEchoReply`: address swap + type flip + checksum
  recompute; non-echo requests are dropped) instead of injecting them into the client's
  gvisor stack. The reply no longer depends on the client's registered data connections,
  so a kernel RTO stall on the single data slot can no longer make the liveness watchdog
  retire a self-recovering generation — in-flight cross-client TCP flows survive the
  stall. The client needed no change: the control-slot reader already correlates replies
  (`readGeneration` → `observeReply`). Tests:
  `pkg/tunnel/control_reply_integration_test.go` (inline v4/v6 reply, reply survives a
  blocked data route, non-echo gets no reply). Semantics: the heartbeat now certifies the
  **control path**; a data-only black hole with an alive control conn is caught by the
  data slot's 180 s read deadline instead of the 15 s watchdog. Most real failures kill
  both conns because the outer SSH/port-forward transport is shared.
- **R3 — UDP/QUIC data-plane transport** (plumbing exists in
  `pkg/endpoint/udp_reverse_bridge.go`): removes in-order TCP HOL entirely; a separate
  effort, still not implemented.

Related field noise: the recurring `[Gvisor-UDP] Disconnected 198.18.0.x:137 <->
127.0.0.1:137: i/o timeout` errors are benign — a peer's NetBIOS name-service packets
arrive for this client's TUN IP, `LocalUDPForwarder` dials `127.0.0.1:137` where
nothing listens, and the 120 s idle deadline (`config.UDPSessionTimeout`) expires. Idle
expiry now logs at debug level ("Idle session closed"); real relay failures keep error
level ("Disconnected").

## 2026-11-30: Resource profiles, static budgets, and matched benchmarks

A separate historical report described a local CLI at 100% CPU followed by server OOM.
The trigger and version were not retained. The work below does **not** claim to reproduce
or root-cause that incident. It adds repeatable diagnostics and bounds tunnel-owned server
packet bytes. The observed idle/reconnect CPU samples did not reproduce 100% CPU.

### Profile and overload procedure

`pkg/tunnel/resource_profile_test.go` runs server, client, and sink roles in independent
helper processes. Every role writes CPU, heap, goroutine, and RFC3339-timestamp metadata;
there is no production pprof listener. Run all scenarios with:

```sh
rm -rf /tmp/kubevpn-resource-profiles-after
KUBEVPN_RESOURCE_PROFILE=1 \
KUBEVPN_RESOURCE_PROFILE_DIR=/tmp/kubevpn-resource-profiles-after \
  go test ./pkg/tunnel \
  -run '^(TestResourceProfileSuite|TestResourceBudgetMemoryPlateauIntegration)$' \
  -v -timeout=120s

go tool pprof -top \
  /tmp/kubevpn-resource-profiles-after/reconnect-client-198.18.0.2.cpu.pprof
go tool pprof -top \
  /tmp/kubevpn-resource-profiles-after/flood-server.heap.pprof
```

The flood scenario registers a real sink data connection and then stops reading it. One
client sends 60,000-byte IP payloads to that sink, producing actual route/writer backlog
instead of relying on malformed-packet drops. In the recorded enforcement run, the source
reached **16,777,216 bytes** (its 16 MiB high water), emitted **511,165 `budget_client`
drops**, and emitted **zero `budget_global` drops**. Counts vary by run; nonzero client
shedding with zero global shedding is the assertion.

Normal accounting peaks were **4 KiB idle** and **8 KiB during forced reconnects**, far
below the 12 MiB client and 96 MiB global low-water values. Five flood/join/cooldown cycles
ended with zero client/global charges, stable goroutine counts (2 in the test process), and
HeapInuse of approximately **2.91–2.94 MiB** rather than a monotonic increase. These are
fixture measurements, not a universal server RSS guarantee.

Production thresholds and their coverage are documented in
[18](18-gvisor-network-stack.md#75-server-resource-budgets-resource_budgetgo). The 128 MiB
global high-water limit reserves at least 384 MiB of the documented 512 MiB lower server
memory envelope for gVisor state, sockets, the Go runtime, and other allocations.

### Matched throughput evidence

Early sequential runs showed significant regressions on some paths. CPU/allocation profiles
identified a duplicate source-key conversion and timer-mutex admission on every zero-charge
release. The final implementation reuses source keys, skips that mutex for ordinary refunds,
and caches accounts on `clientStack` and `bufferedTCP`. The final comparison used the same
benchmark binary sources for baseline and current code, alternating one full matrix at a
time so time-varying load affected both sides. Each side had ten 2-second samples per path.
The exact artifacts were `/tmp/kubevpn-resource-final-baseline.txt`,
`/tmp/kubevpn-resource-final-current.txt`, and `/tmp/kubevpn-resource-benchstat.txt`.

Reproduce the matrix with two checkouts assigned to `BASELINE_REPO` and `CURRENT_REPO`:

```sh
for i in {1..10}; do
  go -C "$BASELINE_REPO" test ./pkg/tunnel -run '^$' \
    -bench '^BenchmarkCrossClientThroughput$' -benchmem -benchtime=2s -count=1 \
    >> /tmp/kubevpn-resource-final-baseline.txt
  go -C "$CURRENT_REPO" test ./pkg/tunnel -run '^$' \
    -bench '^BenchmarkCrossClientThroughput$' -benchmem -benchtime=2s -count=1 \
    >> /tmp/kubevpn-resource-final-current.txt
done
"$(go env GOPATH)/bin/benchstat" \
  /tmp/kubevpn-resource-final-baseline.txt \
  /tmp/kubevpn-resource-final-current.txt
```

| Path | sec/op p-value | Interpretation |
|---|---:|---|
| A→B, 1 flow | 0.143 | No significant regression |
| A→cluster, 1 flow | 0.218 | No significant regression |
| A→B, 8 flows | 0.529 | No significant regression |
| A→cluster, 8 flows | 0.247 | No significant regression |
| Obfuscated A→B, 1 flow | 0.739 | No significant regression |
| Obfuscated A→cluster, 1 flow | 0.436 | No significant regression |
| Obfuscated A→B, 8 flows | 0.739 | No significant regression |
| Obfuscated A→cluster, 8 flows | 0.436 | No significant regression |

The geomean changed by **+0.38% sec/op**, **-0.40% B/s**, and **-0.06% B/op**;
`allocs/op` fell by **4.44%** overall, with significant reductions on several cluster paths
and no significant increase on any path. All throughput comparisons had `n=10`. Earlier
non-interleaved regressions are not hidden by these results; they motivated the hot-path
changes and the final alternating methodology. This remains clean-loopback evidence on
Apple M1 Pro darwin/arm64, not a WAN, real-TUN, or production throughput guarantee.

## Remaining work

- **CI minikube e2e** (real RTT): `iperf3` A→B single-stream vs `-P 8`, and A→cluster, on both
  transports; sample gvisor send window to quantify bottleneck #4 (4MB window vs BDP).
- **Bottleneck #2/#3** (only if the e2e shows the residual gap matters under real RTT): shard B's
  inter-client stack per flow / right-size the gvisor buffers, and revisit single-flow slot pinning.

## Related docs

- [01-network-architecture.md](01-network-architecture.md) — full data path, connection pool, MTU
- [47-portforward-blackhole-liveness.md](47-portforward-blackhole-liveness.md) — port-forward instability
- [48-shared-server-gvisor-stack.md](48-shared-server-gvisor-stack.md) — server-side stack model
- [49-ssh-dataplane-bypass.md](49-ssh-dataplane-bypass.md) — SSH transport that also shows the symptom
