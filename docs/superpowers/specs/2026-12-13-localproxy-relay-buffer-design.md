# Localproxy Relay Explicit-Buffer Experiment Design

> Date: 2026-12-13
> Base: `68d42ab841a9e7569936557eac803fb9e89ba9bf`
> Status: approved design; written specification pending user review

## 1. Context

`pkg/localproxy/relay.go:13` currently copies each relay direction with
`io.Copy(dst, src)`. The representative host-egress profile attributes 44.95%
cumulative CPU to this call. That evidence admits one bounded experiment; it does
not prove that an explicit buffer improves production throughput.

The accepted fixture is identified by blob
`f3d5bfab6865cd9aebdeff88b0ebb2869a7b5399`. Its five baseline samples for
`BenchmarkProxyOutThroughput/host-egress/socks5/flows=1` show substantial
variation, so candidates must be compared with matched alternating runs rather
than by subtracting unrelated historical results.

## 2. Goal

Test whether an explicit copy buffer improves localproxy relay performance
without changing protocol, lifecycle, cancellation, or error-handling behavior.
Select at most one fixed buffer size and retain it only when it passes every
quantitative and correctness gate.

## 3. Scope and Non-goals

- Modify only the copy operation and its focused test/benchmark evidence.
- Do not change SOCKS5, HTTP CONNECT, connector, listener, or tunnel logic.
- Do not add CLI flags, environment variables, runtime tuning APIs, or public
  configuration.
- Do not introduce `sync.Pool`, platform-specific splice/sendfile paths, socket
  buffer tuning, or queue changes in this experiment.
- Do not weaken any lifecycle, cancellation, half-close, or benchmark regression.
- Do not claim production or WAN improvement from loopback results alone.

## 4. Implementation

Each relay direction uses:

```go
io.CopyBuffer(writerOnly{dst}, readerOnly{src}, make([]byte, size))
```

The wrappers expose only `Write` or `Read`, preventing `io.CopyBuffer` from
bypassing the supplied buffer through `WriterTo` or `ReaderFrom`. Each direction
owns one heap buffer for the duration of that copy. This introduces at most two
buffer allocations per proxied connection and keeps allocation behavior distinct
from buffer-size effects.

Candidates are 16, 64, 128, 256, and 512 KiB. The control is 32 KiB, matching the
standard library's default copy buffer. After selection, production retains one
fixed size and no candidate-selection hook.

The following remain unchanged:

- two concurrent copy directions and the `WaitGroup` join;
- existing copy error handling;
- TCP `CloseWrite` behavior;
- active-client and destination `context.AfterFunc` cancellation;
- connection and listener ownership.

## 5. Experiment Method

1. Freeze the final fixture and require it to be unchanged by both control and
   candidate builds. Record Git revision and fixture blob for every result set.
2. Run the control and each candidate on the same Apple M1 Pro host without
   concurrent heavyweight work.
3. Alternate control and candidate executions in paired rounds. Run at least
   five pairs per candidate, using identical benchmark selectors and parameters.
4. Measure all host-egress and controlled cluster-connector modes, SOCKS5 and
   HTTP CONNECT, one and eight flows. Use `2s` throughput samples.
5. Measure short-connection latency with fixed `200x` samples and initial
   TIME_WAIT at most 10, checking that per-connection buffer allocation does not
   cause an unacceptable regression.
6. Capture `ns/op`, `MB/s`, `B/op`, `allocs/op`, and short-connection p95/p99.
   Use `benchstat` for Go benchmark comparisons and retain unmodified raw output.
7. If results are sensitive to candidate order, add another paired block rather
   than selecting the best run.

## 6. Acceptance Gates

A candidate is eligible for retention only when all conditions hold:

1. Median throughput improves by at least 10%, or another approved primary
   metric (p99 latency or CPU per byte) improves by at least 10%.
2. The improvement direction holds in at least four of five paired samples.
3. The `benchstat` delta has `p < 0.05`.
4. No other affected median throughput, p99 latency, or CPU metric regresses by
   more than 5%.
5. Short-connection allocation and latency costs remain within the same 5%
   regression budget; a throughput win cannot hide a short-connection regression.
6. All correctness and lifecycle tests pass with no data corruption, new silent
   loss, goroutine leak, or connection-ownership regression.

If several candidates pass, select the smallest buffer that achieves the best
passing throughput within 2% of the maximum passing median. This avoids retaining
larger per-connection memory for a negligible incremental gain.

If no candidate passes, remove the experiment and keep `io.Copy`. Do not introduce
pooling as a fallback within this experiment.

## 7. Correctness Verification

Run the existing real-listener lifecycle tests for both protocols, including:

- half-close response preservation;
- cancellation terminating destination and accepted-client connections;
- destination connect failure;
- worker termination after client close;
- stalled handshake timeout;
- accepted-sink cleanup.

Also run:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Run these commands after every change and before every commit. Recapture the
localproxy baseline after a retained production change and update the fixture
revision/blob evidence. If the fixture itself changes, recapture both control and
candidate results with that identical fixture.

## 8. Delivery and Rollback

- Keep the production buffer change, raw A/B results, and documentation in
  logical commits with verification before each commit.
- Update `docs/21-local-proxy.md` only if the retained implementation changes the
  documented copy behavior or allocation contract.
- Record negative results so rejected buffer sizes are not retried without new
  evidence.
- Revert any retained candidate that later shows a correctness regression or
  fails the stated A/B gates. The fallback is the original `io.Copy` call.
- Real cluster, cross-client, external proxy-out, and SSH scenarios remain NOT
  VERIFIED until separately executed in their authorized environments.
