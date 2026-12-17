# KubeVPN Transport Performance Optimization Design

> Date: 2026-12-12
> Base: `master` at `5426c3e1d`
> Status: design approved; written specification pending user review

## 1. Context

KubeVPN has several related but distinct data paths:

1. Local application traffic traverses the TUN device, the client packet pipeline,
   one data connection, TLS and stream obfuscation, the outer Kubernetes
   port-forward or SSH transport, the traffic manager, and a per-client gVisor
   stack before reaching a cluster destination.
2. Cross-client traffic additionally traverses server-side route selection and
   the destination client's packet pipeline.
3. `proxy-out` terminates SOCKS5 or HTTP CONNECT and relays byte streams through
   either `HostConnector` (`--egress`) or the Kubernetes cluster connector.
4. Port-forward and SSH are alternative outer transports with different API
   server, encryption, forwarding, and recovery behavior.

The current tree already contains packet buffer pools, size-class allocation,
length-aware reads, batched TUN I/O, batched framed writes, zero-copy header
layout, and cross-client throughput fixtures. Recent results also show that some
batching changes have modest or variable effects. Repeating those changes without
new evidence is out of scope.

The initial benchmark inventory is concentrated in `pkg/tunnel` and `pkg/tun`.
There is no committed localproxy throughput benchmark, and loopback fixtures do
not model real WAN RTT, a real TUN device, Kubernetes port-forward, or SSH.

## 2. Goals

1. Improve overall transport performance using reproducible evidence across:
   - macOS to cluster Pod/Service traffic;
   - client-to-client traffic;
   - `proxy-out` in host-egress and cluster modes;
   - port-forward and SSH outer transports.
2. Measure single-flow and multi-flow throughput, mixed-workload latency, CPU,
   allocation, and packet loss independently for each path.
3. Optimize shared hot spots only after profiles and A/B experiments identify
   them. One optimization must be attributable to one measured hypothesis.
4. Preserve existing CLI defaults, wire format, packet ownership, backpressure,
   half-close, timeout, cancellation, and reconnection behavior.
5. Keep raw results and environment metadata sufficient to reproduce every
   claimed improvement.

## 3. Non-goals

- No QUIC/UDP replacement, additional production data connections, or wire
  protocol redesign in this project. A structural transport limitation found by
  the measurements requires a separately approved design.
- No speculative global queue, buffer, gVisor, or socket tuning.
- No per-packet production logging, global metrics lock, or mandatory per-packet
  telemetry overhead.
- No change to existing command parameters or default behavior.
- No claim that loopback throughput represents WAN, real-TUN, or production
  throughput.
- No weakening of correctness tests or environment requirements to obtain a
  passing performance result.

## 4. Measurement Architecture

Use one measurement contract with four independent scenario families. A result
from one family must not be presented as proof of improvement in another.

| Scenario | Required path | Primary measurements |
|---|---|---|
| macOS to cluster | TUN → client → port-forward/SSH → traffic manager → gVisor → destination | Single/multi-flow throughput, RTT, CPU |
| Client A to B | A → traffic manager RouteHub → B → destination | Aggregate throughput, loss, request latency |
| `proxy-out` | SOCKS5/HTTP CONNECT → host or cluster connector | Bulk throughput, connection latency, relay CPU |
| Outer transport | Same workload over port-forward and SSH | Throughput, RTT, CPU/byte, recovery effects |

### 4.1 Microbenchmarks

Reuse and extend existing fixtures for:

- TUN reads and dispatch;
- datagram reads and framed batch writes;
- client slot and socket writer activity;
- RouteHub selection and delivery;
- gVisor packet injection and forwarding.

Cover 64-byte, default-MTU, and maximum legal frames, with single-packet and
batched bursts. Report `ns/op`, `MB/s`, `B/op`, and `allocs/op`. Use `benchstat`
for comparisons. Small-frame cases are evaluated primarily by latency and work
per packet, not by a small `MB/s` value alone.

### 4.2 End-to-end integration benchmarks

Existing real-component tunnel fixtures cover raw TCP/TLS, statistics enabled and
disabled, cluster and cross-client routing, bulk traffic, and mixed interactive
traffic. Keep those fixtures and their cleanup barriers intact.

Add localproxy benchmarks that use real TCP listeners and the production SOCKS5
and HTTP CONNECT handlers:

- `HostConnector` with a real loopback destination;
- cluster mode with a controlled forwarding boundary, keeping Kubernetes lookup
  costs separate from steady-state relay costs;
- one and multiple long-lived flows;
- short-connection request/response latency;
- half-close, cancellation, connect failure, and complete worker cleanup.

Benchmarks must measure bytes received by the destination, not only bytes written
into a local kernel buffer. Fixed-workload comparisons are required where varying
`b.N` would change allocation or latency meaning.

### 4.3 Real-environment acceptance

Run the same business workload against:

1. macOS to a cluster Pod and Service;
2. client A to client B;
3. `proxy-out --egress` and cluster mode;
4. port-forward and SSH outer transports.

Record the Git revision, machine, OS/architecture, Go version, cluster context,
RTT, packet size, flow count, TLS/obfuscation state, command, and unmodified raw
output. An unavailable environment is reported as not verified. A loopback or
fake-transport result cannot substitute for that entry.

## 5. Profiling and Optimization Workflow

### Phase 1 — Freeze baselines

Run existing tunnel benchmarks without competing heavyweight workloads. Add the
missing localproxy and real-transport fixtures before changing their production
implementations. Store baseline output with the benchmark parameters.

### Phase 2 — Rank measured hot spots

Collect CPU and allocation profiles for the selected workload. Use block or mutex
profiles only when queueing or contention is a stated hypothesis. Produce a ranked
list containing:

```text
scenario → hot spot → profile evidence → hypothesis → affected shared paths → expected metric
```

No production change is justified only by source-code appearance.

### Phase 3 — Change one hot spot

Implement the smallest change that tests one hypothesis. Preserve public and
protocol contracts. Run the affected end-to-end path plus every shared-path
regression fixture. Compare against the frozen baseline using identical commands.

### Phase 4 — Accept, reject, or escalate

Accept only a result that meets Section 7. Revert a change that has no measured
benefit or causes a correctness regression. If profiles demonstrate that the
single outer TCP transport is the dominant structural limit, stop local tuning
and write a separate transport design rather than expanding this project.

Implementation plans are incremental. The first plan covers missing baseline
fixtures, profiling, and at most one selected hot spot. Each later hot spot gets
its own implementation plan after new profile evidence is available. The overall
program is not complete until every required scenario has a verified result.

## 6. Correctness and Error Handling

Every optimization must preserve:

- exact frame contents and uint16 length limits;
- positive short-write progress without replaying partial frames;
- packet reference ownership and final buffer recycling;
- blocking backpressure and existing bounded-drop policies;
- SOCKS5/HTTP CONNECT half-close behavior and buffered bytes;
- connection cancellation, timeout, reconnect, and route cleanup;
- control-heartbeat progress and traffic-manager client isolation;
- complete goroutine and listener cleanup.

Fault-injection tests must cover read/write errors, cancellation during queued
work, reconnects, half-close, and destination failure. Concurrent fake-clientset
checks must not claim conflict correctness that the fake API cannot provide.

## 7. Performance Acceptance Gates

Each candidate optimization is evaluated independently:

1. Run at least five same-machine, same-parameter before/after samples. Report
   medians and ranges; use `benchstat` for Go microbenchmarks.
2. At least one primary metric must improve by at least 10% in median:
   - throughput increases;
   - request p99 latency decreases; or
   - CPU per byte decreases.
3. The improvement direction must hold in at least four of five paired samples.
4. Median throughput, p99 latency, and CPU for other affected scenarios must not
   regress by more than 5% without stopping delivery for analysis.
5. For Go microbenchmarks, the `benchstat` delta must have `p < 0.05`. For real
   environment runs, if the primary metric's range exceeds 20% of its median,
   increase the sample count to ten paired runs. If the range still exceeds 20%,
   make no performance claim until the fixture or environment is stabilized.
   Never select the best run.
6. No data corruption, additional silent loss, goroutine leak, ownership error,
   or lifecycle regression is allowed.

The initial three-sample run in Section 10 is exploratory evidence and does not
meet the five-sample acceptance gate by itself.

## 8. Verification Matrix

Run the repository verification loop for production changes:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Run real-cluster tests with the documented remote test-cluster context. Run
real-TUN tests with the `tun` tag on demand. CGO is disabled, so race-detector
availability is not assumed.

The performance report must include the exact benchmark commands and results for
all affected paths. Full completion requires all four real-environment scenario
families; an unavailable SSH or multi-client environment remains explicitly open
rather than being silently omitted.

## 9. Commits, Documentation, and Rollback

- Keep baseline fixtures, each production hot-spot optimization, and unrelated
  cleanup in separate logical commits.
- Update the relevant architecture documents when a change alters the documented
  data path or ownership contract.
- Record negative results as well as accepted improvements so discarded ideas
  are not retried without new evidence.
- Revert a rejected optimization with its production change as one logical unit.
  Keep a generally useful benchmark only when it is correct, deterministic enough
  to be useful, and not presented as proof of a failed optimization.

## 10. Initial Exploratory Baseline

Environment: Apple M1 Pro, darwin/arm64, current `master`, no competing
heavyweight test or build command. The command completed successfully in
409.410 seconds:

```bash
go test ./pkg/tunnel -run '^$' \
  -bench 'Benchmark(CrossClientModes|CrossClientMixedModes|ClientDataPath)$' \
  -benchmem -benchtime=2s -count=3
```

Unmodified output is stored beside this document in
`2026-12-12-kubevpn-transport-performance-baseline.txt`.

### 10.1 Client data-path medians

| Frame size | Burst | Median ns/op | Median MB/s |
|---:|---:|---:|---:|
| 64 | 1 | 68,128 | 0.94 |
| 64 | 32 | 716,628 | 2.86 |
| 1,415 | 1 | 33,476 | 42.27 |
| 1,415 | 32 | 500,581 | 90.45 |
| 65,533 | 1 | 45,345 | 1,445.21 |
| 65,533 | 32 | 1,225,161 | 1,711.66 |

The 64-byte single-packet samples range from 27,857 to 142,287 ns/op. This is a
high-variance characterization result, not evidence for a particular fix.

### 10.2 Bulk path medians with statistics enabled

| Transport | Path | Flows | Median MB/s |
|---|---|---:|---:|
| raw TCP | cross-client | 1 | 140.30 |
| raw TCP | cross-client | 8 | 146.60 |
| raw TCP | cluster | 1 | 161.19 |
| raw TCP | cluster | 8 | 157.62 |
| TLS | cross-client | 1 | 259.93 |
| TLS | cross-client | 8 | 273.88 |
| TLS | cluster | 1 | 242.21 |
| TLS | cluster | 8 | 236.38 |

TLS appearing faster than raw TCP in this fixture must not be interpreted as
encryption improving production networking. Transport, batching, and scheduler
interactions require isolated comparisons.

### 10.3 Mixed-workload medians with statistics enabled

| Transport | Bulk MB/s | Request p99 |
|---|---:|---:|
| raw TCP | 131.00 | 41.043 ms |
| TLS | 204.50 | 30.686 ms |

These samples contain substantial run-to-run variation. They establish the need
for paired repeated comparisons; they do not establish a causal regression or a
universal production bottleneck.

### 10.4 Coverage not provided by this run

This run does not measure localproxy, real TUN devices, actual Kubernetes
port-forward, SSH, real RTT, or a remote cluster. Those entries remain required
by the approved measurement design and must be added or executed before overall
completion is claimed.
