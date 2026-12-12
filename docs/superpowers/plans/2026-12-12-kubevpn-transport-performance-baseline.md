# KubeVPN Transport Performance Measurement Foundation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build reproducible localproxy and real-environment performance measurements, capture full baseline/profile evidence, and admit at most one subsequent production hot spot only when the evidence supports it.

**Architecture:** Add real-listener benchmarks around the existing localproxy handlers without changing relay production code. Add a scenario-neutral curl matrix runner for macOS/cluster, client-to-client, proxy-out, port-forward, and SSH measurements. Freeze raw results and profiles before selecting any production change; this plan itself changes tests, tooling, and performance evidence only.

**Tech Stack:** Go 1.26+, Go benchmarks and pprof, `golang.org/x/net/proxy`, Bash, curl, Python 3 standard library, kubectl, existing KubeVPN CLI and test cluster.

## Global Constraints

- Preserve existing CLI defaults, wire format, packet ownership, backpressure, half-close, timeout, cancellation, and reconnection behavior.
- Do not add production data connections, QUIC/UDP, wire protocol changes, global metrics locks, or per-packet production logging.
- Do not tune queue, buffer, gVisor, socket, batch, or relay code without a profile-backed hypothesis.
- Tests requiring a real cluster use `//go:build integration`; no new non-integration test may require a kubeconfig.
- Measure bytes received by the destination, not only writes admitted by a local kernel.
- Use at least five paired before/after samples for optimization claims; the exploratory three-sample tunnel baseline is not an acceptance result.
- Require a median throughput, p99, or CPU/byte improvement of at least 10%, with the same direction in at least four of five pairs, before accepting a future optimization.
- For Go microbenchmarks require `benchstat` `p < 0.05`; for real runs with a primary-metric range above 20% of its median, increase to ten pairs and make no claim if variance remains above 20%.
- Do not regress another affected median throughput, p99, or CPU metric by more than 5%.
- An unavailable real environment remains explicitly not verified; loopback results cannot replace it.
- The representative planning profile does not select a production hot spot: `packetConn.Write` is defined in `pkg/tunnel/connpool_bench_test.go`, while gVisor buffer allocation belongs to a dependency boundary excluded from speculative changes.
- Follow `plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"` logging conventions if production logging is ever touched; this plan adds no production logging.
- After every change and before every commit—not only in Task 6—run this exact verification loop in order: `go build ./...`, `go vet ./pkg/...`, `go test ./pkg/...`, and `make ut-compile`.

---

## File Map

- Create `pkg/localproxy/relay_bench_test.go`: real TCP sink, SOCKS5/HTTP CONNECT clients, host-egress and controlled cluster-mode benchmarks, bulk and short-connection measurements.
- Create `hack/perf/real-matrix.sh`: repeatable curl-based scenario runner with concurrency, raw JSONL output, no credential logging, and overwrite protection.
- Create `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt`: unmodified localproxy benchmark output.
- Create `docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt`: pprof summaries for representative localproxy workloads.
- Create `docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt`: five-sample tunnel output for the existing benchmark matrix.
- Create `docs/superpowers/specs/2026-12-12-real-*.jsonl`: available real-environment raw measurements; absent scenarios remain explicitly unverified in the final report.

---

### Task 1: Localproxy Bulk and Short-Connection Benchmarks

**Files:**
- Create: `pkg/localproxy/relay_bench_test.go`
- Consume unchanged production paths: `pkg/localproxy/socks5.go`, `pkg/localproxy/httpconnect.go`, `pkg/localproxy/host.go`

**Interfaces:**
- Consumes: `Connector`, `NewHostConnector()`, `serveSOCKS5`, `serveHTTPConnect`.
- Produces: `BenchmarkProxyOutThroughput` and `BenchmarkProxyOutConnect`, each covering `host-egress` and `cluster-connector`, `socks5` and `http-connect`.

- [ ] **Step 1: Add the complete benchmark fixture**

Create `pkg/localproxy/relay_bench_test.go` with this content:

```go
package localproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xproxy "golang.org/x/net/proxy"
)

const proxyBenchChunkSize = 32 * 1024

type proxyBenchConnector struct{ addr string }

func (c proxyBenchConnector) Connect(ctx context.Context, _ string, _ int) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", c.addr)
}

type proxyBenchSink struct {
	addr        string
	listener    net.Listener
	echo        bool
	received    atomic.Int64
	wg          sync.WaitGroup
	closeOnce   sync.Once
	mu          sync.Mutex
	connections map[net.Conn]struct{}
	closed      bool
}

func newProxyBenchSink(tb testing.TB, echo bool) *proxyBenchSink {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &proxyBenchSink{
		addr:        ln.Addr().String(),
		listener:    ln,
		echo:        echo,
		connections: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.accept()
	tb.Cleanup(s.Close)
	return s
}

func (s *proxyBenchSink) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		_ = s.listener.Close()
		for conn := range s.connections {
			_ = conn.Close()
		}
	})
	s.wg.Wait()
}

func (s *proxyBenchSink) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.connections[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() {
				_ = conn.Close()
				s.mu.Lock()
				delete(s.connections, conn)
				s.mu.Unlock()
			}()
			buf := make([]byte, proxyBenchChunkSize)
			for {
				n, readErr := conn.Read(buf)
				if n > 0 {
					s.received.Add(int64(n))
					if s.echo && writeProxyBenchAll(conn, buf[:n]) != nil {
						return
					}
				}
				if readErr != nil {
					return
				}
			}
		}()
	}
}

func TestProxyBenchSinkCleanupClosesAcceptedConnections(t *testing.T) {
	var client net.Conn
	var watchdog *time.Timer
	var watchdogFired atomic.Bool
	t.Cleanup(func() {
		if watchdog != nil {
			watchdog.Stop()
		}
		if client != nil {
			_ = client.Close()
		}
		if watchdogFired.Load() {
			t.Error("sink cleanup required the client watchdog to unblock")
		}
	})

	sink := newProxyBenchSink(t, false)
	conn, err := net.DialTimeout("tcp", sink.addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client = conn
	watchdog = time.AfterFunc(time.Second, func() {
		watchdogFired.Store(true)
		_ = conn.Close()
	})

	if err = writeProxyBenchAll(conn, []byte{1}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for sink.received.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := sink.received.Load(); got != 1 {
		t.Fatalf("sink received %d bytes, expected 1", got)
	}
	// The client remains open. Sink cleanup must close the accepted server side.
}

func startProxyBenchServer(b *testing.B, protocol string, connector Connector) string {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		switch protocol {
		case "socks5":
			_ = serveSOCKS5(ctx, ln, connector)
		case "http-connect":
			_ = serveHTTPConnect(ctx, ln, connector)
		default:
			panic("unknown benchmark protocol " + protocol)
		}
	}()
	b.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

func dialProxyBench(protocol, proxyAddr, targetAddr string) (net.Conn, error) {
	var conn net.Conn
	switch protocol {
	case "socks5":
		dialer, err := xproxy.SOCKS5("tcp", proxyAddr, nil, xproxy.Direct)
		if err != nil {
			return nil, err
		}
		conn, err = dialer.Dial("tcp", targetAddr)
		if err != nil {
			return nil, err
		}
	case "http-connect":
		var err error
		conn, err = net.DialTimeout("tcp", proxyAddr, 5*time.Second)
		if err != nil {
			return nil, err
		}
		if _, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr); err != nil {
			_ = conn.Close()
			return nil, err
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = conn.Close()
			return nil, fmt.Errorf("CONNECT status %s", resp.Status)
		}
	default:
		return nil, fmt.Errorf("unknown benchmark protocol %s", protocol)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	return conn, nil
}

func writeProxyBenchAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func BenchmarkProxyOutThroughput(b *testing.B) {
	for _, mode := range []string{"host-egress", "cluster-connector"} {
		for _, protocol := range []string{"socks5", "http-connect"} {
			for _, flows := range []int{1, 8} {
				b.Run(fmt.Sprintf("%s/%s/flows=%d", mode, protocol, flows), func(b *testing.B) {
					sink := newProxyBenchSink(b, false)
					var connector Connector
					target := sink.addr
					if mode == "host-egress" {
						connector = NewHostConnector()
					} else {
						connector = proxyBenchConnector{addr: sink.addr}
						target = "service.default.svc.cluster.local:80"
					}
					proxyAddr := startProxyBenchServer(b, protocol, connector)

					conns := make([]net.Conn, flows)
					for i := range conns {
						conn, err := dialProxyBench(protocol, proxyAddr, target)
						if err != nil {
							b.Fatal(err)
						}
						conns[i] = conn
					}
					defer func() {
						for _, conn := range conns {
							_ = conn.Close()
						}
					}()

					chunk := make([]byte, proxyBenchChunkSize)
					var remaining atomic.Int64
					remaining.Store(int64(b.N))
					errCh := make(chan error, flows)
					var writers sync.WaitGroup
					b.SetBytes(proxyBenchChunkSize)
					b.ReportAllocs()
					b.ResetTimer()
					for _, conn := range conns {
						writers.Add(1)
						go func() {
							defer writers.Done()
							for remaining.Add(-1) >= 0 {
								if err := writeProxyBenchAll(conn, chunk); err != nil {
									errCh <- err
									return
								}
							}
						}()
					}
					writers.Wait()
					close(errCh)
					for err := range errCh {
						if err != nil {
							b.Fatal(err)
						}
					}

					expected := int64(b.N) * proxyBenchChunkSize
					deadline := time.Now().Add(30 * time.Second)
					for sink.received.Load() < expected && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
					b.StopTimer()
					if got := sink.received.Load(); got != expected {
						b.Fatalf("sink received %d bytes, expected %d", got, expected)
					}
				})
			}
		}
	}
}

func BenchmarkProxyOutConnect(b *testing.B) {
	for _, mode := range []string{"host-egress", "cluster-connector"} {
		for _, protocol := range []string{"socks5", "http-connect"} {
			b.Run(mode+"/"+protocol, func(b *testing.B) {
				sink := newProxyBenchSink(b, true)
				var connector Connector
				target := sink.addr
				if mode == "host-egress" {
					connector = NewHostConnector()
				} else {
					connector = proxyBenchConnector{addr: sink.addr}
					target = "service.default.svc.cluster.local:80"
				}
				proxyAddr := startProxyBenchServer(b, protocol, connector)
				payload := make([]byte, 64)
				latencies := make([]time.Duration, b.N)
				b.SetBytes(64)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					conn, err := dialProxyBench(protocol, proxyAddr, target)
					if err == nil {
						err = writeProxyBenchAll(conn, payload)
					}
					if err == nil {
						_, err = io.ReadFull(conn, payload)
					}
					if conn != nil {
						_ = conn.Close()
					}
					if err != nil {
						b.Fatal(err)
					}
					latencies[i] = time.Since(start)
				}
				b.StopTimer()
				sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
				b.ReportMetric(float64(proxyBenchPercentile(latencies, 0.95))/float64(time.Microsecond), "request-p95-us")
				b.ReportMetric(float64(proxyBenchPercentile(latencies, 0.99))/float64(time.Microsecond), "request-p99-us")
			})
		}
	}
}

func proxyBenchPercentile(values []time.Duration, percentile float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	index := int(float64(len(values)-1)*percentile + 0.5)
	return values[index]
}
```

- [ ] **Step 2: Run the benchmark smoke matrix**

Run:

```bash
gofmt -w pkg/localproxy/relay_bench_test.go
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOut(Throughput|Connect)$' \
  -benchtime=10x -count=1
```

Expected: all eight bulk sub-benchmarks and four short-connection sub-benchmarks complete with `PASS`; bulk output includes `MB/s`, and short-connection output includes `request-p95-us` and `request-p99-us`.

- [ ] **Step 3: Run the localproxy correctness suite**

Run:

```bash
go test ./pkg/localproxy -count=1
```

Expected: `PASS`, including `TestProxyBenchSinkCleanupClosesAcceptedConnections`, which keeps the client open and fails if a watchdog client close is needed to release sink cleanup; `TestProxyOutE2ECase` may skip only because its explicit real-cluster environment gate is unset.

- [ ] **Step 4: Commit the benchmark fixture**

```bash
git add pkg/localproxy/relay_bench_test.go
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git commit -m "test: add localproxy transport benchmarks"
```

---

### Task 2: Real-Environment Scenario Matrix Runner

**Files:**
- Create: `hack/perf/real-matrix.sh`

**Interfaces:**
- Consumes required environment variables: `SCENARIO`, `TRANSPORT`, `TARGET_URL`, `OUTPUT`.
- Consumes optional environment variables: `PROXY_URL`, `RUNS` (default `5`), `FLOWS` (default `1`), `EXPECTED_PAYLOAD_BYTES` (default `0`, meaning no fixed-size assertion), `CLUSTER_CONTEXT` (default `not-applicable`), `RTT_MS` (default `0`), `TLS` (default `not-applicable`), and `OBFUSCATION` (default `not-applicable`).
- Produces: one JSON object per run in an atomically created new `OUTPUT` file. Each row retains scenario, transport, revision, platform, run, flow count, elapsed monotonic `wall_seconds`, individual `request_seconds`, and aggregate throughput; it also records Go version, cluster context, RTT, expected bytes per flow, TLS/obfuscation state, and a sanitized command description.
- Refuses an existing output with exit 2 before any request. Raw curl diagnostics and credential-bearing target/proxy URLs are never printed or written.

- [ ] **Step 1: Add the matrix runner**

Create `hack/perf/real-matrix.sh` with this content:

```bash
#!/usr/bin/env bash
set -euo pipefail

[[ -n "${SCENARIO:-}" ]] || { echo "set SCENARIO to cluster, crossclient, or proxy-out" >&2; exit 2; }
[[ -n "${TRANSPORT:-}" ]] || { echo "set TRANSPORT to port-forward, ssh, host-egress, or cluster-connector" >&2; exit 2; }
[[ -n "${TARGET_URL:-}" ]] || { echo "set TARGET_URL to a fixed-size HTTP payload" >&2; exit 2; }
[[ -n "${OUTPUT:-}" ]] || { echo "set OUTPUT to a new JSONL path" >&2; exit 2; }
RUNS="${RUNS:-5}"
FLOWS="${FLOWS:-1}"
PROXY_URL="${PROXY_URL:-}"
EXPECTED_PAYLOAD_BYTES="${EXPECTED_PAYLOAD_BYTES:-0}"
CLUSTER_CONTEXT="${CLUSTER_CONTEXT:-not-applicable}"
RTT_MS="${RTT_MS:-0}"
TLS="${TLS:-not-applicable}"
OBFUSCATION="${OBFUSCATION:-not-applicable}"

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || { echo "RUNS must be a positive integer" >&2; exit 2; }
[[ "$FLOWS" =~ ^[1-9][0-9]*$ ]] || { echo "FLOWS must be a positive integer" >&2; exit 2; }
[[ "$EXPECTED_PAYLOAD_BYTES" =~ ^(0|[1-9][0-9]*)$ ]] || { echo "EXPECTED_PAYLOAD_BYTES must be a non-negative integer" >&2; exit 2; }
[[ "$RTT_MS" =~ ^[0-9]+([.][0-9]+)?$ ]] || { echo "RTT_MS must be a non-negative number" >&2; exit 2; }
[[ -n "$CLUSTER_CONTEXT" ]] || { echo "CLUSTER_CONTEXT must not be empty" >&2; exit 2; }
[[ -n "$TLS" ]] || { echo "TLS must not be empty" >&2; exit 2; }
[[ -n "$OBFUSCATION" ]] || { echo "OBFUSCATION must not be empty" >&2; exit 2; }
for tool in curl python3 git go; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 2; }
done

# Bash noclobber uses exclusive creation, so competing runners cannot share evidence.
if ! (set -o noclobber; : >"$OUTPUT") 2>/dev/null; then
  echo "refusing to create output; path exists or is not writable" >&2
  exit 2
fi
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
revision="$(git rev-parse HEAD)"
platform="$(uname -srm)"
go_version="$(go version)"
export SCENARIO TRANSPORT TARGET_URL PROXY_URL EXPECTED_PAYLOAD_BYTES
export CLUSTER_CONTEXT RTT_MS TLS OBFUSCATION revision platform go_version

for ((run = 1; run <= RUNS; run++)); do
  python3 - "$workdir" "$FLOWS" "$run" >>"$OUTPUT" <<'PY'
import json
import os
import pathlib
import subprocess
import sys
import time

workdir = pathlib.Path(sys.argv[1])
flows, run = map(int, sys.argv[2:4])
command = [
    "curl", "--fail", "--silent", "--output", "/dev/null",
    "--write-out", "%{time_total} %{size_download}\n", "--max-time", "120",
]
if os.environ["PROXY_URL"]:
    command.extend(["--proxy", os.environ["PROXY_URL"]])
command.append(os.environ["TARGET_URL"])

processes = []
started_ns = time.monotonic_ns()
for flow in range(1, flows + 1):
    with (workdir / str(flow)).open("w") as output:
        process = subprocess.Popen(command, stdout=output, stderr=subprocess.DEVNULL)
    processes.append(process)
status = 0
for flow, process in enumerate(processes, start=1):
    returncode = process.wait()
    if returncode:
        status = returncode
        print(
            f"run {run} flow {flow}: request failed; curl diagnostics suppressed",
            file=sys.stderr,
        )
finished_ns = time.monotonic_ns()
if status:
    raise SystemExit(status)

rows = []
for flow in range(1, flows + 1):
    seconds, size = (workdir / str(flow)).read_text().strip().split()
    rows.append((float(seconds), int(size)))
if not rows or any(seconds < 0 or size <= 0 for seconds, size in rows):
    raise SystemExit("empty or invalid response payload")
expected_bytes = int(os.environ["EXPECTED_PAYLOAD_BYTES"])
if expected_bytes and any(size != expected_bytes for _, size in rows):
    raise SystemExit("response payload size did not match EXPECTED_PAYLOAD_BYTES")
wall_seconds = (finished_ns - started_ns) / 1_000_000_000
if wall_seconds <= 0:
    raise SystemExit("invalid elapsed wall time")
total_bytes = sum(size for _, size in rows)
result = {
    "scenario": os.environ["SCENARIO"],
    "transport": os.environ["TRANSPORT"],
    "revision": os.environ["revision"],
    "platform": os.environ["platform"],
    "go_version": os.environ["go_version"],
    "cluster_context": os.environ["CLUSTER_CONTEXT"],
    "rtt_ms": float(os.environ["RTT_MS"]),
    "tls": os.environ["TLS"],
    "obfuscation": os.environ["OBFUSCATION"],
    "command": "curl --fail --silent --output /dev/null --max-time 120 [--proxy PROXY_URL] TARGET_URL; URL values omitted",
    "run": run,
    "flows": flows,
    "expected_payload_bytes": expected_bytes,
    "wall_seconds": wall_seconds,
    "total_bytes": total_bytes,
    "aggregate_MBps": total_bytes / wall_seconds / 1_000_000,
    "request_seconds": [seconds for seconds, _ in rows],
}
print(json.dumps(result, sort_keys=True))
PY
done
```

Then make it executable:

```bash
chmod +x hack/perf/real-matrix.sh
```

- [ ] **Step 2: Check syntax and required-variable failures**

Run:

```bash
bash -n hack/perf/real-matrix.sh
env -i PATH="$PATH" HOME="$HOME" hack/perf/real-matrix.sh
```

Expected: syntax check exits 0; the second command exits 2 and prints `set SCENARIO to cluster, crossclient, or proxy-out`.

- [ ] **Step 3: Run a two-flow local HTTP smoke test**

Run:

```bash
smoke_dir="$(mktemp -d)"
python3 - "$smoke_dir" <<'PY'
from pathlib import Path
import sys
Path(sys.argv[1], 'payload').write_bytes(b'k' * (4 * 1024 * 1024))
PY
python3 -m http.server 18080 --bind 127.0.0.1 --directory "$smoke_dir" >"$smoke_dir/http.log" 2>&1 &
server_pid=$!
trap 'kill "$server_pid" 2>/dev/null || true; rm -rf "$smoke_dir"' EXIT
python3 - <<'PY'
import socket
import time
for _ in range(100):
    try:
        with socket.create_connection(('127.0.0.1', 18080), timeout=0.1):
            break
    except OSError:
        time.sleep(0.05)
else:
    raise SystemExit('HTTP server did not become ready')
PY
SCENARIO=cluster TRANSPORT=port-forward \
TARGET_URL=http://127.0.0.1:18080/payload \
OUTPUT="$smoke_dir/smoke.jsonl" RUNS=1 FLOWS=2 EXPECTED_PAYLOAD_BYTES=4194304 \
CLUSTER_CONTEXT=not-applicable RTT_MS=0 TLS=not-applicable OBFUSCATION=not-applicable \
  hack/perf/real-matrix.sh
python3 - "$smoke_dir/smoke.jsonl" <<'PY'
import json
import math
from pathlib import Path
import sys
row = json.loads(Path(sys.argv[1]).read_text())
assert row['flows'] == 2
assert row['expected_payload_bytes'] == 4 * 1024 * 1024
assert row['total_bytes'] == 8 * 1024 * 1024
assert row['wall_seconds'] > 0
assert math.isclose(row['aggregate_MBps'], row['total_bytes'] / row['wall_seconds'] / 1_000_000)
assert len(row['request_seconds']) == 2
assert row['cluster_context'] == 'not-applicable'
assert row['rtt_ms'] == 0
assert row['tls'] == row['obfuscation'] == 'not-applicable'
print('real-matrix smoke: PASS')
PY
kill "$server_pid"
trap - EXIT
rm -rf "$smoke_dir"
```

Expected: `real-matrix smoke: PASS`; the JSONL has one run with exactly 8 MiB across two flows and aggregate throughput derived from elapsed wall time.

- [ ] **Step 4: Run timing, credential, atomic-creation, and metadata regressions**

Run this harness from the repository root. The fake curl controls launch and reported-request durations without changing the runner; the bounded fake-git barrier makes the historical check-then-touch race reproducible. Credential tests use real curl and malformed URLs, so no network service is needed.

```bash
python3 - <<'PY'
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import textwrap
import time
import unittest

REPO = Path.cwd().resolve()
RUNNER = REPO / 'hack/perf/real-matrix.sh'

class RealMatrixRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='real-matrix-test-')
        self.root = Path(self.tempdir.name)
        self.fakebin = self.root / 'bin'
        self.fakebin.mkdir()

    def tearDown(self):
        self.tempdir.cleanup()

    def install_fake_curl(self):
        path = self.fakebin / 'curl'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            set -euo pipefail
            if [[ -n "${FAKE_CURL_SLEEP:-}" ]]; then
              sleep "$FAKE_CURL_SLEEP"
            fi
            printf '%s %s\\n' "${FAKE_CURL_SECONDS:-0.010000}" "${FAKE_CURL_BYTES:-1024}"
        '''))
        path.chmod(0o755)

    def install_barrier_git(self):
        path = self.fakebin / 'git'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import sys
            import time
            state = os.environ.get('MATRIX_TEST_GIT_BARRIER')
            if state:
                barrier = Path(state)
                barrier.mkdir(exist_ok=True)
                (barrier / str(os.getpid())).touch()
                deadline = time.monotonic() + 0.75
                while len(list(barrier.iterdir())) < 2 and time.monotonic() < deadline:
                    time.sleep(0.005)
            real_git = os.environ['REAL_GIT']
            os.execv(real_git, [real_git, *sys.argv[1:]])
        '''))
        path.chmod(0o755)

    def environment(self, output, **overrides):
        env = os.environ.copy()
        for name in (
            'SCENARIO', 'TRANSPORT', 'TARGET_URL', 'PROXY_URL', 'OUTPUT', 'RUNS', 'FLOWS',
            'EXPECTED_PAYLOAD_BYTES', 'CLUSTER_CONTEXT', 'RTT_MS', 'TLS', 'OBFUSCATION',
        ):
            env.pop(name, None)
        env.update({
            'SCENARIO': 'cluster', 'TRANSPORT': 'port-forward',
            'TARGET_URL': 'http://127.0.0.1:9/unused', 'OUTPUT': str(output),
            'RUNS': '1', 'FLOWS': '1', 'EXPECTED_PAYLOAD_BYTES': '0',
            'CLUSTER_CONTEXT': 'not-applicable', 'RTT_MS': '0',
            'TLS': 'not-applicable', 'OBFUSCATION': 'not-applicable',
        })
        env.update({key: str(value) for key, value in overrides.items()})
        if list(self.fakebin.iterdir()):
            env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        return env

    def run_runner(self, output, **overrides):
        return subprocess.run(
            [str(RUNNER)], cwd=REPO, env=self.environment(output, **overrides),
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15,
        )

    def test_concurrent_wall_time_is_elapsed_and_drives_throughput(self):
        self.install_fake_curl()
        output = self.root / 'wall.jsonl'
        started = time.monotonic()
        result = self.run_runner(
            output, RUNS=1, FLOWS=2, EXPECTED_PAYLOAD_BYTES=1024,
            FAKE_CURL_SLEEP='0.25', FAKE_CURL_SECONDS='0.010000',
        )
        elapsed = time.monotonic() - started
        self.assertEqual(result.returncode, 0, result.stderr)
        row = json.loads(output.read_text())
        self.assertEqual(row['request_seconds'], [0.01, 0.01])
        self.assertGreaterEqual(row['wall_seconds'], 0.15)
        self.assertLessEqual(row['wall_seconds'], elapsed + 0.05)
        self.assertGreater(row['wall_seconds'], 5 * max(row['request_seconds']))
        self.assertEqual(row['total_bytes'], 2048)
        self.assertTrue(math.isclose(
            row['aggregate_MBps'], row['total_bytes'] / row['wall_seconds'] / 1_000_000,
            rel_tol=1e-12,
        ))

    def test_failure_never_exposes_target_url_credentials(self):
        output = self.root / 'target.jsonl'
        target = 'http://target-user:target-secret@[::1'
        result = self.run_runner(output, TARGET_URL=target)
        captured = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('request failed', result.stderr)
        self.assertNotIn('target-user:target-secret', captured)
        self.assertNotIn(target, captured)

    def test_failure_never_exposes_proxy_url_credentials(self):
        output = self.root / 'proxy.jsonl'
        proxy = 'http://proxy-user:proxy-secret@[::1'
        result = self.run_runner(output, PROXY_URL=proxy)
        captured = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('request failed', result.stderr)
        self.assertNotIn('proxy-user:proxy-secret', captured)
        self.assertNotIn(proxy, captured)

    def test_atomic_output_creation_allows_exactly_one_race_winner(self):
        self.install_fake_curl()
        self.install_barrier_git()
        output = self.root / 'race.jsonl'
        env = self.environment(
            output, RUNS=3, FLOWS=2, EXPECTED_PAYLOAD_BYTES=1024,
            FAKE_CURL_SLEEP='0.05', MATRIX_TEST_GIT_BARRIER=str(self.root / 'git-barrier'),
            REAL_GIT=shutil.which('git'),
        )
        processes = [
            subprocess.Popen(
                [str(RUNNER)], cwd=REPO, env=env,
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
            for _ in range(2)
        ]
        results = []
        for process in processes:
            stdout, stderr = process.communicate(timeout=15)
            results.append((process.returncode, stdout, stderr))
        self.assertEqual(sorted(result[0] for result in results), [0, 2], results)
        rows = [json.loads(line) for line in output.read_text().splitlines()]
        self.assertEqual(len(rows), 3, rows)
        self.assertEqual([row['run'] for row in rows], [1, 2, 3])

    def test_metadata_and_expected_payload_validation(self):
        self.install_fake_curl()
        output = self.root / 'metadata.jsonl'
        result = self.run_runner(
            output, EXPECTED_PAYLOAD_BYTES=1024, CLUSTER_CONTEXT='context.test',
            RTT_MS='12.5', TLS='enabled', OBFUSCATION='disabled',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        row = json.loads(output.read_text())
        self.assertEqual(row['cluster_context'], 'context.test')
        self.assertEqual(row['rtt_ms'], 12.5)
        self.assertEqual(row['tls'], 'enabled')
        self.assertEqual(row['obfuscation'], 'disabled')
        self.assertEqual(row['expected_payload_bytes'], 1024)
        self.assertTrue(row['go_version'])
        self.assertTrue(row['command'])
        self.assertNotIn('http://127.0.0.1', row['command'])
        mismatch = self.root / 'mismatch.jsonl'
        result = self.run_runner(mismatch, EXPECTED_PAYLOAD_BYTES=2048)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(mismatch.read_text(), '')

unittest.main(verbosity=2)
PY
```

Expected: five tests pass. The two-flow test requires elapsed `wall_seconds` to exceed five times the largest reported request duration and verifies `aggregate_MBps == total_bytes / wall_seconds / 1_000_000`. Both credential tests require nonzero exit and reject userinfo or complete URLs in captured output. The race requires return codes `[0, 2]` and exactly the winner's three sequential rows. The metadata test also requires a nonzero-size mismatch to fail without appending a row.

- [ ] **Step 5: Commit the runner**

```bash
git add hack/perf/real-matrix.sh docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git commit -m "test: harden real transport performance evidence"
```

---

### Task 3: Freeze Five-Sample Localproxy and Tunnel Baselines

**Files:**
- Create: `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt`
- Create: `docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt`
- Uses: `pkg/localproxy/relay_bench_test.go`
- Uses: existing `pkg/tunnel/client_data_path_bench_test.go` and `pkg/tunnel/xclient_throughput_test.go`

**Interfaces:**
- Consumes: the two benchmark entry points from Task 1 and the existing tunnel benchmark entry points.
- Produces: raw five-sample outputs used as the frozen A/B baseline for any later production plan.

- [ ] **Step 1: Capture the localproxy baseline without competing heavyweight work**

Run the long-lived and short-connection benchmarks separately. Each short operation creates two TCP connections; fixed iterations avoid macOS ephemeral-port exhaustion caused by time-driven calibration.

```bash
set -o pipefail
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOutThroughput$' \
  -benchmem -benchtime=2s -count=5 \
  2>&1 | tee docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOutConnect$' \
  -benchmem -benchtime=200x -count=5 \
  2>&1 | tee -a docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
```

Before the Connect command, require initial TIME_WAIT sockets to be at most 10. Expected: both commands exit 0 with `PASS`; every host-egress, cluster-connector, SOCKS5, and HTTP CONNECT sub-benchmark has five samples. Do not increase the fixed 200-operation count on macOS without checking ephemeral-port capacity and initial TIME_WAIT state.

- [ ] **Step 2: Capture the tunnel five-sample baseline**

Run:

```bash
set -o pipefail
go test ./pkg/tunnel -run '^$' \
  -bench 'Benchmark(CrossClientModes|CrossClientMixedModes|ClientDataPath)$' \
  -benchmem -benchtime=2s -count=5 \
  2>&1 | tee docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt
```

Expected: exit 0 and `PASS`; do not run builds, tests, or other benchmarks concurrently with this command.

- [ ] **Step 3: Validate sample counts and raw-output integrity**

Run:

```bash
python3 - <<'PY'
from collections import Counter
from pathlib import Path

for filename, expected in [
    ('docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt', 5),
    ('docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt', 5),
]:
    counts = Counter()
    for line in Path(filename).read_text().splitlines():
        if line.startswith('Benchmark'):
            counts[line.split()[0]] += 1
    assert counts, filename
    assert set(counts.values()) == {expected}, (filename, counts)
    assert 'PASS' in Path(filename).read_text(), filename
    print(filename, 'sample counts: PASS')
PY
```

Expected: both files print `sample counts: PASS`.

- [ ] **Step 4: Commit the frozen baselines**

```bash
git add \
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt \
  docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git commit -m "docs: record transport performance baselines"
```

---

### Task 4: Capture Representative CPU and Allocation Profiles

**Files:**
- Create: `docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt`
- Create: `/tmp/kubevpn-localproxy-host.cpu`
- Create: `/tmp/kubevpn-localproxy-host.mem`
- Create: `/tmp/kubevpn-tunnel-cluster.cpu`
- Create: `/tmp/kubevpn-tunnel-cluster.mem`

**Interfaces:**
- Consumes: `BenchmarkProxyOutThroughput/host-egress/socks5/flows=1` and the existing tunnel TLS cluster benchmark.
- Produces: production-only hot-spot classification; test-fixture allocations are not candidates.

- [ ] **Step 1: Profile localproxy host-egress steady-state relay**

Run:

```bash
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOutThroughput/host-egress/socks5/flows=1$' \
  -benchtime=5s -count=1 \
  -cpuprofile /tmp/kubevpn-localproxy-host.cpu \
  -memprofile /tmp/kubevpn-localproxy-host.mem
{
  echo '=== localproxy host-egress CPU ==='
  go tool pprof -top -nodecount=40 /tmp/kubevpn-localproxy-host.cpu
  echo '=== localproxy host-egress alloc_space ==='
  go tool pprof -top -sample_index=alloc_space -nodecount=40 /tmp/kubevpn-localproxy-host.mem
} > docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt
```

Expected: benchmark exits 0; the profile file contains CPU and `alloc_space` sections.

- [ ] **Step 2: Profile the TLS cluster path**

Run:

```bash
go test ./pkg/tunnel -run '^$' \
  -bench 'BenchmarkCrossClientModes/TLS/stats=on/cluster/flows=1$' \
  -benchtime=5s -count=1 \
  -cpuprofile /tmp/kubevpn-tunnel-cluster.cpu \
  -memprofile /tmp/kubevpn-tunnel-cluster.mem
go tool pprof -top -nodecount=40 /tmp/kubevpn-tunnel-cluster.cpu
go tool pprof -top -sample_index=alloc_space -nodecount=40 /tmp/kubevpn-tunnel-cluster.mem
```

Expected: benchmark exits 0. Inspect both outputs and exclude functions defined only in `_test.go` files from production candidates.

- [ ] **Step 3: Apply the hot-spot admission rule**

A candidate is admissible only when all conditions hold:

1. Its owning production function accounts for at least 10% of flat or cumulative CPU, or at least 10% of `alloc_space`.
2. `go tool pprof -list='<fully-qualified-function>' /tmp/kubevpn-localproxy-host.cpu` or the corresponding memory profile attributes the cost to specific production lines.
3. A one-change experiment can test the hypothesis without altering protocol, ownership, backpressure, or lifecycle contracts.
4. The candidate is not in `pkg/tunnel/connpool_bench_test.go`, another `_test.go` fixture, or an external dependency that requires a redesign.
5. The expected metric maps to a frozen baseline from Task 3.

If no function satisfies every condition, make no production change in this plan. If one function satisfies every condition, stop after Task 6 and write a separate single-hot-spot implementation plan containing the exact lines, regression fixture, and A/B commands. Do not start that production change under this measurement plan.

- [ ] **Step 4: Commit the localproxy profile evidence**

```bash
git add docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git commit -m "docs: record localproxy performance profile"
```

---

### Task 5: Execute Available Real-Environment Scenarios

**Files:**
- Uses: `hack/perf/real-matrix.sh`
- Creates when the corresponding environment is available: `docs/superpowers/specs/2026-12-12-real-<scenario>-<transport>-<flows>.jsonl`

**Interfaces:**
- Consumes: an already running 64 MiB fixed-size HTTP target and an already established KubeVPN connection or proxy listener.
- Every real runner invocation sets `EXPECTED_PAYLOAD_BYTES=67108864`, `CLUSTER_CONTEXT="$KUBE_CONTEXT"`, measured `RTT_MS="$PERF_RTT_MS"`, and observed non-secret `TLS="$PERF_TLS_STATE"` / `OBFUSCATION="$PERF_OBFUSCATION_STATE"` values.
- Produces: raw JSONL measurements for every available scenario; unavailable scenarios are explicitly reported as not verified.

Run Steps 1–7 in the same Bash shell. Step 1 enables `set -euo pipefail` and installs an `EXIT` trap whose ownership flags must remain live through every scenario and any mid-scenario failure.

- [ ] **Step 1: Deploy the fixed-size cluster target in the test namespace**

Use the documented remote context, never the unreachable default `orbstack` context. Check both names before creating either resource. `--ignore-not-found` makes an absent resource return empty output while an API failure still aborts the shell. Record ownership immediately after each successful create/expose; the trap never deletes a resource whose flag is zero:

```bash
set -euo pipefail
export KUBECONFIG=/data/.kube/config
export KUBE_CONTEXT=kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027
export PERF_NAMESPACE=default
created_deployment=0
created_service=0
cleanup_perf_target() {
  local status=$?
  local cleanup_status=0
  if ((created_service)); then
    kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
      delete service kubevpn-perf-target --ignore-not-found || cleanup_status=$?
    created_service=0
  fi
  if ((created_deployment)); then
    kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
      delete deployment kubevpn-perf-target --ignore-not-found || cleanup_status=$?
    created_deployment=0
  fi
  if ((status == 0)); then
    status=$cleanup_status
  fi
  return "$status"
}
trap cleanup_perf_target EXIT

existing_deployment="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  get deployment kubevpn-perf-target --ignore-not-found -o name)"
existing_service="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  get service kubevpn-perf-target --ignore-not-found -o name)"
if [[ -n "$existing_deployment" || -n "$existing_service" ]]; then
  printf 'pre-existing performance target resources; refusing to create or delete them\n' >&2
  exit 2
fi

kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  create deployment kubevpn-perf-target --image=nginx:1.27-alpine
created_deployment=1
kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  rollout status deployment/kubevpn-perf-target --timeout=120s
kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  exec deployment/kubevpn-perf-target -- \
  dd if=/dev/urandom of=/usr/share/nginx/html/payload bs=1m count=64
kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  expose deployment kubevpn-perf-target --port=80 --target-port=80
created_service=1
```

Expected: deployment becomes available, the payload has exactly 64 MiB, and Service `kubevpn-perf-target` exists. If either identically named resource already exists, Step 1 exits 2 before creation and the trap deletes nothing. A later rollout, payload, expose, scenario, validation, or commit failure triggers deletion of only the resources whose ownership flags were set.

- [ ] **Step 2: Measure macOS to Service through port-forward transport**

After establishing the normal KubeVPN connection using the remote context, measure the target RTT in milliseconds and inspect the active connection's TLS and obfuscation settings. Set only non-secret state values; do not use the local-smoke `not-applicable` placeholders for real evidence:

```bash
: "${PERF_RTT_MS:?set to the measured target RTT in milliseconds}"
: "${PERF_TLS_STATE:?set to the observed TLS state, such as enabled or disabled}"
: "${PERF_OBFUSCATION_STATE:?set to the observed obfuscation state, such as enabled or disabled}"
```

```bash
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=8 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-8.jsonl \
  hack/perf/real-matrix.sh
```

Expected: each new JSONL contains five successful runs. A failed DNS, connection, timeout, or HTTP result is an environment failure to diagnose, not a passing performance sample.

- [ ] **Step 3: Measure macOS to Pod IP and client-to-client paths**

Get the target Pod IP and measure the direct Pod URL:

```bash
POD_IP="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  get pod -l app=kubevpn-perf-target -o jsonpath='{.items[0].status.podIP}')"
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="http://$POD_IP/payload" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-pod-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
```

For client-to-client, start the same fixed-size HTTP payload on client B and set `TARGET_URL` to client B's KubeVPN TUN IP and actual HTTP port. Then run:

```bash
SCENARIO=crossclient TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$CLIENT_B_PAYLOAD_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-crossclient-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
```

Expected: five successful runs when client B is available. If no second client is available, record `crossclient: NOT VERIFIED (second client unavailable)`; do not substitute the cluster result.

- [ ] **Step 4: Measure both proxy-out connector modes**

Start standalone cluster mode on `127.0.0.1:1081`, then run:

```bash
SCENARIO=proxy-out TRANSPORT=cluster-connector RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
PROXY_URL=socks5h://127.0.0.1:1081 \
TARGET_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload \
OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-cluster-connector-1.jsonl \
  hack/perf/real-matrix.sh
```

Stop that listener. Start standalone `kubevpn proxy-out --listen-socks 127.0.0.1:1081 --egress` under an active KubeVPN connection, then run:

```bash
SCENARIO=proxy-out TRANSPORT=host-egress RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
PROXY_URL=socks5h://127.0.0.1:1081 \
TARGET_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload \
OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-host-egress-1.jsonl \
  hack/perf/real-matrix.sh
```

Expected: each mode produces five successful runs and is compared only with its own baseline.

- [ ] **Step 5: Measure the SSH outer transport**

Reconnect using the user's existing SSH jump configuration and verify the active data path is SSH. Use the same Service URL and output schema:

```bash
SCENARIO=cluster TRANSPORT=ssh RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-ssh-1.jsonl \
  hack/perf/real-matrix.sh
```

Expected: five successful runs only when SSH credentials and a reachable SSH data path are available. Otherwise record `ssh: NOT VERIFIED (SSH data path unavailable)` and do not compare port-forward output as though it were SSH.

- [ ] **Step 6: Validate and commit only successfully generated real results**

```bash
python3 - <<'PY'
import json
import math
from pathlib import Path
import subprocess

expected_by_name = {
    '2026-12-12-real-cluster-port-forward-1.jsonl': ('cluster', 'port-forward', 1),
    '2026-12-12-real-cluster-port-forward-8.jsonl': ('cluster', 'port-forward', 8),
    '2026-12-12-real-cluster-pod-port-forward-1.jsonl': ('cluster', 'port-forward', 1),
    '2026-12-12-real-crossclient-port-forward-1.jsonl': ('crossclient', 'port-forward', 1),
    '2026-12-12-real-proxy-out-cluster-connector-1.jsonl': ('proxy-out', 'cluster-connector', 1),
    '2026-12-12-real-proxy-out-host-egress-1.jsonl': ('proxy-out', 'host-egress', 1),
    '2026-12-12-real-cluster-ssh-1.jsonl': ('cluster', 'ssh', 1),
}
paths = sorted(Path('docs/superpowers/specs').glob('2026-12-12-real-*.jsonl'))
if not paths:
    print('no real results were generated; keep all scenarios unverified')
    raise SystemExit(0)
revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
for path in paths:
    assert path.name in expected_by_name, (str(path), 'missing scenario expectations')
    scenario, transport, flows = expected_by_name[path.name]
    rows = [json.loads(line) for line in path.read_text().splitlines()]
    assert len(rows) == 5, (str(path), len(rows))
    assert [row['run'] for row in rows] == [1, 2, 3, 4, 5], str(path)
    for row in rows:
        assert row['scenario'] == scenario, (str(path), row['scenario'])
        assert row['transport'] == transport, (str(path), row['transport'])
        assert row['revision'] == revision, (str(path), row['revision'])
        assert row['flows'] == flows, (str(path), row['flows'])
        assert row['platform'], str(path)
        assert row['go_version'], str(path)
        assert row['cluster_context'] and row['cluster_context'] != 'not-applicable', str(path)
        assert isinstance(row['rtt_ms'], (int, float)) and row['rtt_ms'] > 0, str(path)
        assert row['tls'] and row['tls'] != 'not-applicable', str(path)
        assert row['obfuscation'] and row['obfuscation'] != 'not-applicable', str(path)
        assert row['command'], str(path)
        assert row['expected_payload_bytes'] == 67108864, str(path)
        assert row['total_bytes'] == 67108864 * flows, str(path)
        assert row['wall_seconds'] > 0, str(path)
        assert len(row['request_seconds']) == flows, str(path)
        assert all(seconds > 0 for seconds in row['request_seconds']), str(path)
        assert row['aggregate_MBps'] > 0, str(path)
        assert math.isclose(
            row['aggregate_MBps'], row['total_bytes'] / row['wall_seconds'] / 1_000_000,
            rel_tol=1e-12,
        ), str(path)
    print(path, 'five sequential validated real samples: PASS')
subprocess.run(['git', 'add', '--', *map(str, paths)], check=True)
PY
if git diff --cached --quiet; then
  echo 'no real transport results to commit'
else
  go build ./...
  go vet ./pkg/...
  go test ./pkg/...
  make ut-compile
  git commit -m "docs: record real transport performance matrix"
fi
```

Expected: only complete five-run files with sequential run numbers and the scenario-specific scenario, transport, current revision, flow count, 64 MiB per-flow payload, required metadata, and elapsed-wall-time aggregate throughput are committed. Unknown filenames are rejected rather than silently accepted. If no files match the glob, skip the validation and commit, and report every real scenario as not verified instead of creating empty evidence.

- [ ] **Step 7: Close the ownership-aware cleanup path**

The `EXIT` trap is the cleanup path after both successful and failed scenarios. On normal completion, invoke the same guarded function and then disarm the trap; on any failure, let the trap run instead of issuing separate unconditional deletes:

```bash
cleanup_perf_target
trap - EXIT
```

Expected: only the test Service and deployment actually created by Step 1 are deleted. Pre-existing names abort Step 1 with both ownership flags at zero; no path removes the traffic manager or any pre-existing workload.

---

### Task 6: Verification and Single-Hot-Spot Gate

**Files:**
- Reviews all files created by Tasks 1–5.
- Modifies no production source under this plan.

**Interfaces:**
- Consumes: frozen baselines, profile summaries, available real JSONL results, and the admission rule in Task 4.
- Produces: either a measurement-only completion report or one evidence-backed proposal for a separate single-hot-spot plan.

- [ ] **Step 1: Run the repository verification loop**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Expected: every command exits 0. `TestPing` is not used as a performance signal because it requires a raw socket in this environment.

- [ ] **Step 2: Re-run functional and benchmark smoke checks after all changes**

```bash
go test ./pkg/localproxy -count=1
bash -n hack/perf/real-matrix.sh
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOut(Throughput|Connect)$' \
  -benchtime=10x -count=1
```

Expected: all commands exit 0, with the same benchmark sub-test counts as Task 1.

- [ ] **Step 3: Check documentation and working-tree scope**

```bash
git diff --check f8ec08787
git status --short
git diff --name-only f8ec08787
```

Expected: no whitespace errors; only this implementation plan, benchmark, runner, and performance evidence files changed. No `cmd/`, generated protobuf, or production relay/tunnel source appears.

- [ ] **Step 4: Deliver the evidence decision**

Use this exact decision rule:

- If no production function passes every Task 4 admission condition, report `measurement foundation complete; no production hot spot admitted` and stop. Do not claim improved throughput.
- If exactly one production function passes every condition, report its file, line, profile percentage, affected baseline, and proposed single-change hypothesis, then request approval for a separate implementation plan. Do not implement it in this plan.
- If multiple functions pass, select only the one with the largest directly attributable production CPU percentage; when allocation is the primary signal, select the largest directly attributable `alloc_space` percentage instead. Keep every other candidate out of the next plan.

- [ ] **Step 5: Commit any remaining verification evidence**

```bash
git add docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md \
  docs/superpowers/specs hack/perf pkg/localproxy/relay_bench_test.go
git diff --cached --check
git diff --cached --name-only
if git diff --cached --quiet; then
  echo 'no remaining measurement evidence to commit'
else
  git commit -m "docs: complete transport performance measurement foundation"
fi
```

Expected: the staged list contains only this plan and new, uncommitted evidence from Tasks 3–5; if there is no remaining evidence, skip the commit rather than creating an empty one.

## Final Reporting Contract

The final response must distinguish:

1. **Measured foundation completed:** benchmark and runner behavior verified by commands.
2. **Real environments verified:** list only scenarios with complete raw JSONL files.
3. **Not verified:** name missing SSH, second-client, cluster, or other environments explicitly.
4. **Production performance changed:** `no` for this plan.
5. **Next action:** either `no production hot spot admitted` or one exact hot spot with profile evidence and a separate plan request.

Never translate localproxy loopback `MB/s`, synthetic TLS-versus-raw results, or a single best run into a claim of overall KubeVPN improvement.
