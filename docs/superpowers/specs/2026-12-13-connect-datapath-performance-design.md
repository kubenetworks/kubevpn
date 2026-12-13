# Connect Pod/Service and Inter-Client Performance Design

> Date: 2026-12-13
> Base: `4d957b323355a772d52d3034f38f97f34f579b9f`
> Status: approved design; written specification pending user review

## 1. Goal and Non-negotiable Scope

Optimize both production data paths:

1. `kubevpn connect` client traffic to cluster Pod and Service TCP endpoints.
2. Traffic between two clients' KubeVPN TUN IP addresses (inter-client).

Localproxy is not the target of this design. No localproxy result may be used as
evidence for either connect data path.

A retained optimization may initially improve only one path, but the other path
must not regress beyond the approved budget. Overall completion requires a
passing optimization for each path and real-environment A/B verification. A
loopback-only improvement is not overall completion.

## 2. Current Evidence

Fresh eight-flow TLS profiles were captured for both paths on Apple M1 Pro.
The shared `pkg/tunnel/internal/netstack/tcp.go` forwarder accounts for:

- 15.74% cumulative CPU in the cluster path;
- 12.46% cumulative CPU in the inter-client path.

`pprof -list` attributes the cost to the two directional `io.CopyBuffer` calls at
`tcp.go:146` and `tcp.go:153`. Both directions currently use the shared 64 KiB
`config.LPool`.

The route-table `addRouteKey` cost is approximately 0.11%, so route-lock caching
is not a justified first optimization. `wire.readDatagram` has substantial cost,
but changing its reads affects framing, TLS stream behavior, allocation, and
packet ownership and therefore carries more risk than the forwarder buffer.

## 3. Stage A — Netstack Copy Buffer

### 3.1 Candidates and implementation

- Control: 64 KiB, the current behavior.
- Candidates: 16, 32, 128, 256, and 512 KiB.
- Each candidate uses a dedicated `sync.Pool` so short-connection measurements do
  not include a new per-connection heap allocation.
- Only the buffer acquisition used by the two netstack copy directions changes.
- Production retains at most one fixed size and one pool; there is no CLI flag,
  environment variable, or public runtime tuning interface.

Do not change gVisor, framing, route tables, connection topology, copy error
handling, `CloseWrite`, cancellation, deadlines, or packet ownership.

### 3.2 Required workloads

Measure both paths independently:

- cluster Pod/Service TCP;
- inter-client TUN IP to TUN IP.

Each includes:

- one and eight application flows;
- raw TCP and TLS transports;
- bulk throughput and mixed interactive/bulk traffic;
- request p95/p99, CPU per benchmark byte, `B/op`, and `allocs/op`.

Use at least five alternating control/candidate pairs with the same fixture and
source/fixture provenance. Run all throughput scenarios before short-connection
scenarios to avoid TIME_WAIT contamination. Require initial TIME_WAIT at most 10
before every fixed-200x short-connection run.

### 3.3 Retention gates

A candidate may be retained only when all conditions hold:

1. At least one path's primary median throughput improves by at least 10%, or an
   approved p99/CPU-per-byte primary metric improves by at least 10%.
2. The improvement direction holds in at least 80% of matched pairs.
3. The corresponding benchstat throughput-table delta has `p < 0.05`.
4. The other path has no median throughput, p99, or CPU-per-byte regression above
   5%.
5. Multi-flow throughput, short-connection p99, `B/op`, and `allocs/op` remain
   within their 5% regression budgets.
6. All lifecycle, cancellation, half-close, packet-ownership, reconnect, and
   correctness tests pass.

If several candidates pass, choose the smallest buffer whose absolute primary
median throughput is at least 98% of the best passing median. If none passes,
restore the original 64 KiB `config.LPool` behavior and remove the experiment.

Overall completion additionally requires at least one retained passing change for
each path. A single-path result must not be presented as completion of both.

## 4. Stage B — Conditional Wire Read Experiment

Stage B starts only if Stage A retains no candidate. Analyze whether the header
and payload reads in `wire.readDatagram` can be safely coalesced or buffered.

Stage B must preserve:

- the uint16 frame format and maximum payload;
- header/body read ordering and consumed-byte semantics;
- allocator callbacks and size-class selection;
- positive short-read/write progress and partial-frame failure behavior;
- packet buffer ownership and recycling;
- TLS stream behavior and connection closure on undersized buffers.

Stage B receives a separate implementation plan and A/B comparison. It must not
be combined with a Stage A change when attributing results.

## 5. Verification

Every candidate must pass existing multi-component integration fixtures for
cluster and inter-client routing, mixed traffic, packet ownership, cancellation,
reconnect, and lifecycle cleanup. Run after every change and before every commit:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Record raw five-sample results, fixture blobs, source revisions, benchstat output,
CPU timing, and regression calculations. Preserve negative results and remove any
experiment that fails its gates.

Real cluster, client-to-client, port-forward, and SSH runs must use their actual
authorized environments. Any unavailable environment remains NOT VERIFIED; no
synthetic fixture may be presented as its replacement.

## 6. Out of Scope

- localproxy implementation changes;
- gVisor TCP window tuning without real-RTT evidence;
- route-lock caching;
- QUIC/UDP replacement, extra production data connections, or wire-format changes;
- speculative global queue or socket tuning;
- claims of overall completion without both paths and real-environment evidence.
