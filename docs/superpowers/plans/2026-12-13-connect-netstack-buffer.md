# Connect Netstack Buffer Experiment Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Test whether one fixed netstack copy-pool size improves connect-to-Pod/Service and inter-client TCP performance without degrading short connections, mixed traffic, CPU, or correctness.

**Architecture:** Use Go overlays to compile each candidate in a fresh process, avoiding runtime configuration and pool contamination. The control is 64 KiB; candidates are 16, 32, 128, 256, and 512 KiB. Existing production xclient fixtures measure both paths, with explicit mixed and short-connection modes added before the matrix.

**Tech Stack:** Go 1.26+, `sync.Pool`, `io.CopyBuffer`, Go test overlays and benchmarks, `benchstat`, Bash, Python 3 standard library, `/usr/bin/time`.

## Global Constraints

- Only `pkg/tunnel/internal/netstack/tcp.go` production behavior may change, and final production retains at most one fixed size/pool.
- Control: 64 KiB. Candidates: 16, 32, 128, 256, 512 KiB. No CLI flag, environment-controlled production behavior, public tuning API, or per-connection heap allocation.
- Both cluster Pod/Service and inter-client paths are mandatory. One path may win only if the other has no regression above 5%; overall completion requires a passing change for each path and real-environment verification.
- Require at least five alternating pairs, improvement in at least 80%, primary median improvement of at least 10%, and benchstat throughput-table `p < 0.05`.
- Multi-flow throughput, short-connection p99, CPU per benchmark byte, `B/op`, and `allocs/op` use a 5% regression budget. Zero or missing baselines fail closed.
- Preserve gVisor, framing, route tables, copy error handling, `CloseWrite`, cancellation, deadlines, and packet ownership.
- All Throughput runs finish before Connect runs. Every fixed-200x Connect run starts only after a bounded poll reaches TIME_WAIT <= 10.
- Record source revision, fixture blob, raw outputs, CPU timing, benchstat output, and selection rationale. Missing evidence fails closed.
- Real environments remain NOT VERIFIED unless separately executed. Loopback is a filter, not overall completion.
- Run `go build ./...`, `go vet ./pkg/...`, `go test ./pkg/...`, and `make ut-compile` after every change and before every commit.

---

### Task 1: Fixed-Size Netstack Pool Primitive

**Files:**
- Modify: `pkg/tunnel/internal/netstack/tcp.go:142-156`
- Create: `pkg/tunnel/internal/netstack/tcp_buffer_test.go`

**Interfaces:**
- Produces: `const netstackCopyBufferSize = 64 * 1024` and `var netstackCopyPool sync.Pool`.
- Preserves: `io.CopyBuffer` directions, error channels, `Close`, deadlines, and logging.

- [ ] **Step 1: Write the failing pool test**

Create `pkg/tunnel/internal/netstack/tcp_buffer_test.go`:

```go
package netstack

import "testing"

func TestNetstackCopyPoolUsesFixedSizeAndIndependentBuffers(t *testing.T) {
	first := netstackCopyPool.Get().([]byte)
	defer netstackCopyPool.Put(first)
	second := netstackCopyPool.Get().([]byte)
	defer netstackCopyPool.Put(second)
	if len(first) != netstackCopyBufferSize || len(second) != netstackCopyBufferSize {
		t.Fatalf("buffer lengths = %d, %d, expected %d", len(first), len(second), netstackCopyBufferSize)
	}
	if &first[0] == &second[0] {
		t.Fatal("two in-flight copy directions received the same buffer")
	}
}
```

Run:

```bash
go test ./pkg/tunnel/internal/netstack -run '^TestNetstackCopyPoolUsesFixedSizeAndIndependentBuffers$' -count=1
```

Expected: compilation FAIL because `netstackCopyPool` and `netstackCopyBufferSize` are undefined.

- [ ] **Step 2: Add the minimal pool and convert both copy directions**

In `pkg/tunnel/internal/netstack/tcp.go`, after `tcpForwarderMaxInFlight`, add:

```go
const netstackCopyBufferSize = 64 * 1024

var netstackCopyPool = sync.Pool{New: func() any {
	return make([]byte, netstackCopyBufferSize)
}}
```

Replace both copy-buffer blocks exactly:

```go
buf := netstackCopyPool.Get().([]byte)
defer netstackCopyPool.Put(buf)
written, err2 := io.CopyBuffer(remote, conn, buf)
```

and:

```go
buf := netstackCopyPool.Get().([]byte)
defer netstackCopyPool.Put(buf)
written, err2 := io.CopyBuffer(conn, remote, buf)
```

Keep `config.ConnectTimeout` and all other `config` usage intact.

- [ ] **Step 3: Verify the new test and production integration**

```bash
gofmt -w pkg/tunnel/internal/netstack/tcp.go pkg/tunnel/internal/netstack/tcp_buffer_test.go
go test ./pkg/tunnel/internal/netstack -count=1
go test ./pkg/tunnel -run '^(TestCrossClient|TestInterClient|TestPacket|TestRoute)' -count=1
go test ./pkg/tunnel -count=1
```

Expected: all commands exit 0.

- [ ] **Step 4: Verify and commit**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/tunnel/internal/netstack/tcp.go pkg/tunnel/internal/netstack/tcp_buffer_test.go
git diff --cached --check
git commit -m "test: add fixed netstack copy buffer pool"
```

---

### Task 2: Dual-Path Mixed/Connect Fixtures and Overlay Runner

**Files:**
- Modify: `pkg/tunnel/xclient_throughput_test.go` (`runMixed` only)
- Create: `pkg/tunnel/netstack_buffer_bench_test.go`
- Create: `hack/perf/netstack_buffer_ab.sh`

**Interfaces:**
- `runMixed(b, optionalDstIP ...string)` preserves its existing no-argument behavior and accepts a target for cluster/inter-client experiment modes.
- Benchmarks: `BenchmarkNetstackBuffer{Cluster,InterClient}{Modes,MixedModes,Connect}`.
- Overlay input: `.superpowers/netstack-buffer/<candidate>/overlay-<variant>-<pair>.json`.
- Evidence: `.superpowers/relay-buffer` is not used; use `.superpowers/netstack-buffer`.

- [ ] **Step 1: Preserve existing mixed behavior while allowing a target**

Change `BenchmarkCrossClientModes` to accept an optional path filter, preserving all existing no-argument scenarios:

```go
func BenchmarkCrossClientModes(b *testing.B, optionalPath ...string) {
```

Inside the existing path loop, skip nonmatching paths:

```go
if len(optionalPath) > 0 && path != optionalPath[0] {
	continue
}
```

Then change the start of `runMixed` from:

```go
func (h *xclientHarness) runMixed(b *testing.B) {
	ln := h.listen(b, func(c net.Conn) { _, _ = io.Copy(c, c) })
	addr := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(net.ParseIP(xclientBIP).To4()), Port: uint16(ln.Addr().(*net.TCPAddr).Port)}
```

to:

```go
func (h *xclientHarness) runMixed(b *testing.B, optionalDstIP ...string) {
	dstIP := xclientBIP
	if len(optionalDstIP) > 0 {
		dstIP = optionalDstIP[0]
	}
	ln := h.listen(b, func(c net.Conn) { _, _ = io.Copy(c, c) })
	addr := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(net.ParseIP(dstIP).To4()), Port: uint16(ln.Addr().(*net.TCPAddr).Port)}
```

Leave the rest of `runMixed` unchanged. Existing callers with no target still use `xclientBIP`.

- [ ] **Step 2: Add explicit mixed and short-connection benchmarks**

Create `pkg/tunnel/netstack_buffer_bench_test.go`:

```go
package tunnel

import (
	"context"
	"io"
	"net"
	"sort"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func BenchmarkNetstackBufferClusterModes(b *testing.B) {
	BenchmarkCrossClientModes(b, "cluster")
}

func BenchmarkNetstackBufferInterClientModes(b *testing.B) {
	BenchmarkCrossClientModes(b, "crossclient")
}

func runNetstackBufferMixed(b *testing.B, dstIP string) {
	silenceDataPlaneLogs()
	for _, encrypted := range []bool{false, true} {
		transport := "rawTCP"
		if encrypted {
			transport = "TLS"
		}
		b.Run(transport+"/stats=on", func(b *testing.B) {
			h := newXClientHarnessMode(b, 0, encrypted, true, false)
			defer h.close()
			b.ReportAllocs()
			h.runMixed(b, dstIP)
		})
	}
}

func BenchmarkNetstackBufferClusterMixedModes(b *testing.B) {
	runNetstackBufferMixed(b, xclientCIP)
}

func BenchmarkNetstackBufferInterClientMixedModes(b *testing.B) {
	runNetstackBufferMixed(b, xclientBIP)
}

func runNetstackBufferConnect(b *testing.B, dstIP string) {
	silenceDataPlaneLogs()
	for _, encrypted := range []bool{false, true} {
		transport := "rawTCP"
		if encrypted {
			transport = "TLS"
		}
		b.Run(transport+"/stats=on", func(b *testing.B) {
			h := newXClientHarnessMode(b, 0, encrypted, true, false)
			defer h.close()
			ln := h.listen(b, func(c net.Conn) {
				_, _ = io.Copy(c, c)
			})
			addr := tcpip.FullAddress{
				NIC:  1,
				Addr: tcpip.AddrFromSlice(net.ParseIP(dstIP).To4()),
				Port: uint16(ln.Addr().(*net.TCPAddr).Port),
			}
			ctx, cancel := context.WithTimeout(h.ctx, 60*time.Second)
			defer cancel()
			latencies := make([]time.Duration, b.N)
			payload := make([]byte, 64)
			b.SetBytes(64)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				conn, err := gonet.DialContextTCP(ctx, h.clientA, addr, ipv4.ProtocolNumber)
				if err == nil {
					_, err = conn.Write(payload)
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
			b.ReportMetric(float64(latencies[int(float64(len(latencies)-1)*0.95+0.5)])/float64(time.Microsecond), "request-p95-us")
			b.ReportMetric(float64(latencies[int(float64(len(latencies)-1)*0.99+0.5)])/float64(time.Microsecond), "request-p99-us")
		})
	}
}

func BenchmarkNetstackBufferClusterConnect(b *testing.B) {
	runNetstackBufferConnect(b, xclientCIP)
}

func BenchmarkNetstackBufferInterClientConnect(b *testing.B) {
	runNetstackBufferConnect(b, xclientBIP)
}
```

Run:

```bash
gofmt -w pkg/tunnel/xclient_throughput_test.go pkg/tunnel/netstack_buffer_bench_test.go
go test ./pkg/tunnel -run '^$' \
  -bench 'BenchmarkNetstackBuffer(Cluster|InterClient)(Modes|MixedModes|Connect)$' -benchtime=10x -count=1
```

Expected: 12 scenarios per path (eight Modes, two MixedModes, two Connect), 24 in total. Connect rows include p95/p99.

- [ ] **Step 3: Add the overlay matrix runner**

Create `hack/perf/netstack_buffer_ab.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail
root=.superpowers/netstack-buffer
rm -rf "$root" .superpowers/netstack-buffer-selection.txt .superpowers/netstack-buffer-selected.txt
mkdir -p "$root"
command -v benchstat >/dev/null || { echo 'benchstat is required' >&2; exit 2; }
source_revision="$(git rev-parse HEAD)"
fixture=pkg/tunnel/xclient_throughput_test.go
fixture_blob="$(git hash-object "$fixture")"
printf 'source_git_revision=%s\nfixture_path=%s\nfixture_git_blob=%s\n' \
  "$source_revision" "$fixture" "$fixture_blob" >"$root/provenance.txt"

make_overlay() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  local dir="$root/$candidate"
  mkdir -p "$dir"
  python3 - "$size" "$dir/overlay-$variant-$pair.json" <<'PY'
import json
from pathlib import Path
import sys
size = int(sys.argv[1]) * 1024
source = Path('pkg/tunnel/internal/netstack/tcp.go')
text = source.read_text()
needle = 'const netstackCopyBufferSize = 64 * 1024'
if text.count(needle) != 1:
    raise SystemExit('netstack buffer constant not found exactly once')
out = Path('/tmp/kubevpn-netstack-tcp.go')
out.write_text(text.replace(needle, f'const netstackCopyBufferSize = {size}'))
Path(sys.argv[2]).write_text(json.dumps({'Replace': {str(source.resolve()): str(out)}}))
PY
}

run_throughput() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  make_overlay "$candidate" "$variant" "$size" "$pair"
  local dir="$root/$candidate" path suffix result
  for path in cluster crossclient; do
    suffix=Cluster
    if [[ "$path" == crossclient ]]; then suffix=InterClient; fi
    result="$dir/$variant-$pair-$path.txt"
    printf 'source_git_revision=%s\nfixture_path=%s\nfixture_git_blob=%s\n' \
      "$source_revision" "$fixture" "$fixture_blob" >"$result"
    /usr/bin/time -l -o "$dir/$variant-$pair-$path-throughput.time.txt" \
      go test -overlay="$dir/overlay-$variant-$pair.json" ./pkg/tunnel -run '^$' \
      -bench "BenchmarkNetstackBuffer${suffix}(Modes|MixedModes)$" -benchmem -benchtime=2s -count=1 \
      >>"$result"
  done
  test "$(git rev-parse HEAD)" = "$source_revision"
  test "$(git hash-object "$fixture")" = "$fixture_blob"
}

wait_time_wait() {
  local deadline=$((SECONDS + 120)) count
  while true; do
    count=$(netstat -an -p tcp | python3 -c 'import sys; print(sum(line.startswith("tcp") and line.split()[-1]=="TIME_WAIT" for line in sys.stdin))')
    printf 'candidate=%s variant=%s pair=%s time_wait=%s\n' "$1" "$2" "$3" "$count" >>"$root/timewait.log"
    ((count <= 10)) && return 0
    ((SECONDS < deadline)) || return 1
    sleep 1
  done
}

run_connect() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  wait_time_wait "$candidate" "$variant" "$pair"
  local dir="$root/$candidate" path suffix result
  for path in cluster crossclient; do
    suffix=Cluster
    if [[ "$path" == crossclient ]]; then suffix=InterClient; fi
    result="$dir/$variant-$pair-$path.txt"
    /usr/bin/time -l -o "$dir/$variant-$pair-$path-connect.time.txt" \
      go test -overlay="$dir/overlay-$variant-$pair.json" ./pkg/tunnel -run '^$' \
      -bench "BenchmarkNetstackBuffer${suffix}Connect$" -benchmem -benchtime=200x -count=1 \
      >>"$result"
  done
}

for candidate in 16 32 128 256 512; do
  for pair in 1 2 3 4 5; do
    if ((pair % 2 == 1)); then
      run_throughput "$candidate" control 64 "$pair"
      run_throughput "$candidate" candidate "$candidate" "$pair"
    else
      run_throughput "$candidate" candidate "$candidate" "$pair"
      run_throughput "$candidate" control 64 "$pair"
    fi
  done
done
for candidate in 16 32 128 256 512; do
  for pair in 1 2 3 4 5; do
    if ((pair % 2 == 1)); then
      run_connect "$candidate" control 64 "$pair"
      run_connect "$candidate" candidate "$candidate" "$pair"
    else
      run_connect "$candidate" candidate "$candidate" "$pair"
      run_connect "$candidate" control 64 "$pair"
    fi
  done
done

for candidate in 16 32 128 256 512; do
  for path in cluster crossclient; do
    for variant in control candidate; do
      : >"$root/$candidate/$variant-$path.txt"
      for pair in 1 2 3 4 5; do
        command cat "$root/$candidate/$variant-$pair-$path.txt" >>"$root/$candidate/$variant-$path.txt"
      done
    done
    benchstat "$root/$candidate/control-$path.txt" "$root/$candidate/candidate-$path.txt" \
      >"$root/$candidate/benchstat-$path.txt"
  done
done
```

Make it executable:

```bash
chmod +x hack/perf/netstack_buffer_ab.sh
bash -n hack/perf/netstack_buffer_ab.sh
```

- [ ] **Step 4: Verify and commit fixtures/runner**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/tunnel/xclient_throughput_test.go pkg/tunnel/netstack_buffer_bench_test.go hack/perf/netstack_buffer_ab.sh
git diff --cached --check
git commit -m "test: add netstack buffer ab fixtures"
```

---

### Task 3: Execute the Dual-Path Matrix and Select by Evidence

**Files:**
- Uses: `hack/perf/netstack_buffer_ab.sh`
- Creates: `docs/superpowers/specs/2026-12-13-netstack-buffer-results.txt`
- Creates: `docs/superpowers/specs/2026-12-13-netstack-buffer-raw.txt`
- Creates: `.superpowers/netstack-buffer-selected.txt`

**Interfaces:**
- Produces one selection: `0`, `16`, `32`, `128`, `256`, or `512`.

- [ ] **Step 1: Install benchstat and run the matrix without competing work**

```bash
go install golang.org/x/perf/cmd/benchstat@latest
export PATH="$(go env GOPATH)/bin:$PATH"
go version -m "$(command -v benchstat)" > .superpowers/netstack-benchstat-version.txt
hack/perf/netstack_buffer_ab.sh
```

Expected: 100 path-specific result sets (50 matched pairs × two paths), each with eight Modes, two MixedModes, and two Connect scenarios. Every candidate has five matched pairs and one benchstat report per path. No failed run is accepted.

- [ ] **Step 2: Validate schema and calculate primary metrics**

Run:

```bash
python3 - <<'PY'
from pathlib import Path
from statistics import median
import re

root = Path('.superpowers/netstack-buffer')
primaries = {
    'cluster': 'BenchmarkNetstackBufferClusterModes/TLS/stats=on/cluster/flows=1',
    'crossclient': 'BenchmarkNetstackBufferInterClientModes/TLS/stats=on/crossclient/flows=1',
}
for size in (16, 32, 128, 256, 512):
    gains = {}
    for path, primary in primaries.items():
        connect_prefix = 'BenchmarkNetstackBufferClusterConnect'
        if path == 'crossclient':
            connect_prefix = 'BenchmarkNetstackBufferInterClientConnect'
        values = []
        for pair in range(1, 6):
            arms = []
            for variant in ('control', 'candidate'):
                text = (root / str(size) / f'{variant}-{pair}-{path}.txt').read_text()
                assert 'FAIL' not in text and 'panic:' not in text
                rows = [line for line in text.splitlines() if line.startswith('Benchmark')]
                assert len(rows) == 12, (size, pair, variant, path, len(rows))
                connect = [line for line in rows if line.startswith(connect_prefix)]
                assert len(connect) == 2
                for line in connect:
                    assert line.split()[1] == '200', line
                match = next(line for line in rows if line.startswith(primary))
                arms.append(float(re.search(r'([0-9.]+) MB/s', match).group(1)))
            values.append(arms)
        gains[path] = {
            'control_median': median(v[0] for v in values),
            'candidate_median': median(v[1] for v in values),
            'improved_pairs': sum(v[1] > v[0] for v in values),
        }
    print(size, gains)
PY
```

Expected: 12 benchmark rows per path-specific result set (8 Modes + 2 MixedModes + 2 Connect), no failures, two fixed-200x Connect rows per set, and both primary medians/pair directions printed. Any missing row or non-200 Connect sample aborts selection.

For each candidate, use its `benchstat-cluster.txt` and `benchstat-crossclient.txt` **B/s tables** to require `p < 0.05` for every path claimed as improved. Do not use `sec/op`, `B/op`, or `allocs/op` p-values as throughput evidence.

- [ ] **Step 3: Apply the retention rules and record the decision**

For each candidate independently:

- Require at least one path with primary median gain >= 10%, improvement in at least 4/5 pairs, and B/s `p < 0.05`.
- Reject if the other path's median throughput, p99, or CPU/byte regresses > 5%.
- Reject if any multi-flow throughput, Connect p99, Connect `B/op`, or `allocs/op` median regresses > 5%; zero or missing baselines are errors, not exemptions.
- Compute CPU seconds per benchmark byte separately for cluster and inter-client from each result set's `/usr/bin/time` sidecar and its corresponding rows. Do not compare CPU across different machines or fixture revisions.
- If several candidates pass, retain the smallest whose absolute passing primary median is at least 98% of the best passing median.
- If no candidate passes, select zero.

Write exactly one integer to `.superpowers/netstack-buffer-selected.txt` and a human-auditable explanation of every accepted/rejected gate to `docs/superpowers/specs/2026-12-13-netstack-buffer-results.txt`. Include both primary medians, pair directions, p-values, CPU/byte, short-connection allocation/latency, and the smallest-near-best calculation.

- [ ] **Step 4: Archive all evidence and commit**

```bash
python3 - <<'PY'
from pathlib import Path
root = Path('.superpowers/netstack-buffer')
out = Path('docs/superpowers/specs/2026-12-13-netstack-buffer-raw.txt')
with out.open('w') as stream:
    for path in sorted(root.rglob('*')):
        if not path.is_file() or path.name in {'control.txt', 'candidate.txt'}:
            continue
        stream.write(f'===== {path.relative_to(root)} =====\n')
        stream.write(path.read_text())
PY

go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add docs/superpowers/specs/2026-12-13-netstack-buffer-results.txt \
  docs/superpowers/specs/2026-12-13-netstack-buffer-raw.txt
git diff --cached --check
git commit -m "docs: record netstack buffer ab results"
```

Expected: every time sidecar, `provenance.txt`, `timewait.log`, overlay, and benchstat report is archived; generated aggregates alone are excluded.

---

### Task 4: Retain One Pool Size or Restore LPool

**Final outcome (2026-12-14): SELECT 0.** Independent review confirmed that no candidate met the primary retention gate, so no fixed pool size qualifies. The final state restores the original `config.LPool` copy blocks byte-for-byte from `4d957b323`, removes the temporary fixed-pool test and overlay runner, and retains the dual-path mixed/connect fixtures and optional path filtering as reusable regression coverage. The original tunnel baseline and all negative A/B evidence remain unchanged. No production performance improvement is claimed; real cluster, real inter-client, port-forward, SSH, and other real-environment performance validation remain NOT VERIFIED.

**Files:**
- Modify or restore: `pkg/tunnel/internal/netstack/tcp.go`
- Delete on zero: `pkg/tunnel/internal/netstack/tcp_buffer_test.go`
- Delete after decision: `hack/perf/netstack_buffer_ab.sh`
- Retain: `pkg/tunnel/netstack_buffer_bench_test.go` and the mixed fixture change as reusable regression coverage.
- Modify when production changes: `docs/18-gvisor-network-stack.md`, `docs/22-tun-device.md`, and the final tunnel baseline evidence.

**Interfaces:**
- Consumes: `.superpowers/netstack-buffer-selected.txt`.
- Final state: one fixed pool size or the original two `config.LPool` copy blocks.

- [x] **Step 1: Apply selection**

```bash
selected="$(command cat .superpowers/netstack-buffer-selected.txt)"
if test "$selected" = 0; then
  git checkout 4d957b323 -- pkg/tunnel/internal/netstack/tcp.go
  rm pkg/tunnel/internal/netstack/tcp_buffer_test.go
else
  python3 - "$selected" <<'PY'
from pathlib import Path
import sys
path = Path('pkg/tunnel/internal/netstack/tcp.go')
text = path.read_text()
old = 'const netstackCopyBufferSize = 64 * 1024'
new = f'const netstackCopyBufferSize = {int(sys.argv[1]) * 1024}'
assert text.count(old) == 1
path.write_text(text.replace(old, new))
PY
fi
rm hack/perf/netstack_buffer_ab.sh
gofmt -w pkg/tunnel/internal/netstack/tcp.go
```

Expected: zero restores `config.LPool`; nonzero leaves one fixed size. The overlay runner is removed after selection.

- [x] **Step 2: Verify final behavior and fixture lifecycle**

```bash
go test ./pkg/tunnel/internal/netstack -count=1
go test ./pkg/tunnel -count=1
go test ./pkg/tunnel -run '^$' \
  -bench 'BenchmarkNetstackBuffer(Cluster|InterClient)(Modes|MixedModes|Connect)$' -benchtime=10x -count=1
go test ./pkg/localproxy -count=1
```

Expected: all tests and 24 smoke scenarios pass for the selected implementation. Zero restores original behavior; nonzero uses the retained fixed pool.

- [x] **Step 3: Update documentation and final baseline**

For nonzero, document the selected pool size in `docs/18-gvisor-network-stack.md` and `docs/22-tun-device.md`, recapture the tunnel five-sample baseline with the exact final fixture, and record source/fixture provenance. For zero, preserve the original baseline and add no performance claim.

For nonzero, run:

```bash
go test ./pkg/tunnel -run '^$' \
  -bench 'Benchmark(CrossClientModes|CrossClientMixedModes|ClientDataPath)$' \
  -benchmem -benchtime=2s -count=5 \
  > docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt
```

Validate 26 existing benchmark names × 5 samples, zero `FAIL`, and record the final `xclient_throughput_test.go` blob in `docs/superpowers/specs/2026-12-13-netstack-buffer-results.txt`. Zero requires no baseline rewrite.

- [x] **Step 4: Verify and commit the decision**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/tunnel/internal/netstack/tcp.go pkg/tunnel/internal/netstack/tcp_buffer_test.go \
  pkg/tunnel/netstack_buffer_bench_test.go pkg/tunnel/xclient_throughput_test.go \
  hack/perf/netstack_buffer_ab.sh docs/18-gvisor-network-stack.md docs/22-tun-device.md \
  docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt \
  docs/superpowers/specs/2026-12-13-netstack-buffer-results.txt
git diff --cached --check
if test "$selected" = 0; then
  git commit -m "test: reject netstack buffer experiment"
else
  git commit -m "perf: retain measured netstack copy buffer"
fi
```

Expected: zero produces no production behavior change and removes temporary experiment code. Nonzero retains one fixed pool size, documents it, and refreshes evidence. Report each path's result separately and do not claim overall completion until the other path and real environments also pass.
