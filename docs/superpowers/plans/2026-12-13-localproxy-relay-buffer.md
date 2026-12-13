# Localproxy Relay Explicit Buffer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Select at most one fixed explicit relay buffer size through reproducible A/B experiments, retaining it only when throughput, allocation, latency, and correctness gates all pass.

**Architecture:** Add a temporary internal size variable to drive the existing production relay through the same fixture, then remove the experiment hook after selection. Reader/writer-only wrappers force `io.CopyBuffer` to use the supplied heap buffer while preserving both copy directions, `CloseWrite`, cancellation, and existing error behavior.

**Tech Stack:** Go 1.26+, `io.CopyBuffer`, Go benchmarks, `benchstat`, Bash, Python 3 standard library, existing localproxy real-listener fixtures.

## Global Constraints

- Control: 32 KiB. Candidates: 16, 64, 128, 256, and 512 KiB.
- Each relay direction owns one heap buffer; no `sync.Pool`, CLI flag, environment-controlled production behavior, socket tuning, splice/sendfile, or public configuration.
- `KUBEVPN_BENCH_RELAY_BUFFER_SIZE` is a test-only input and is removed together with the experiment harness.
- Preserve both copy directions, `WaitGroup`, copy error handling, TCP `CloseWrite`, active-client/destination cancellation, and connection ownership.
- Require at least five matched alternating pairs, improvement in at least 80% of pairs (4/5 for the initial block, rounded up for supplemental blocks), a primary median improvement of at least 10%, and `benchstat` `p < 0.05`.
- Other affected median throughput, p99, and CPU-per-benchmark-byte metrics must not regress by more than 5%; short-connection `B/op`, `allocs/op`, and p99 use the same 5% budget.
- If several candidates pass, select the smallest buffer whose absolute primary median throughput is at least 98% of the best passing median. If none passes, restore `io.Copy` and delete the experiment code.
- Fail closed unless every result set contains all eight Throughput and four Connect sub-benchmarks, every required metric, exactly 200 iterations on every Connect row, per-scenario CPU timing, and consistent source/fixture provenance.
- Real cluster, cross-client, external proxy-out, and SSH scenarios remain NOT VERIFIED.
- Run `go build ./...`, `go vet ./pkg/...`, `go test ./pkg/...`, and `make ut-compile` after every change and before every commit.

---

### Task 1: Explicit-Buffer Primitive and Regression Test

**Files:**
- Modify: `pkg/localproxy/relay.go`
- Create: `pkg/localproxy/relay_buffer_test.go`

**Interfaces:**
- Produces: `copyRelayBuffer(dst io.Writer, src io.Reader, size int)` and temporary `var relayCopyBufferSize = 32 * 1024`.
- Preserves: `relayConns(left, right net.Conn)` signature and lifecycle behavior.

- [ ] **Step 1: Write the failing test**

Create `pkg/localproxy/relay_buffer_test.go`:

```go
package localproxy

import (
	"bytes"
	"io"
	"testing"
)

type relayFastPathReader struct {
	data    []byte
	maxRead int
}

func (r *relayFastPathReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	r.maxRead = max(r.maxRead, len(p))
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *relayFastPathReader) WriteTo(io.Writer) (int64, error) {
	panic("WriterTo bypassed the explicit buffer")
}

type relayFastPathWriter struct {
	bytes.Buffer
}

func (w *relayFastPathWriter) ReadFrom(io.Reader) (int64, error) {
	panic("ReaderFrom bypassed the explicit buffer")
}

func TestCopyRelayBufferUsesRequestedSizeAndSuppressesFastPaths(t *testing.T) {
	src := &relayFastPathReader{data: bytes.Repeat([]byte{0x5a}, 100)}
	dst := &relayFastPathWriter{}
	copyRelayBuffer(dst, src, 16)
	if src.maxRead != 16 {
		t.Fatalf("maximum read size = %d, expected 16", src.maxRead)
	}
	if !bytes.Equal(dst.Bytes(), bytes.Repeat([]byte{0x5a}, 100)) {
		t.Fatal("relayed payload differs from source")
	}
}
```

Run:

```bash
go test ./pkg/localproxy -run '^TestCopyRelayBufferUsesRequestedSizeAndSuppressesFastPaths$' -count=1
```

Expected: compilation FAIL because `copyRelayBuffer` is undefined.

- [ ] **Step 2: Implement the minimal primitive**

Replace `pkg/localproxy/relay.go` with:

```go
package localproxy

import (
	"io"
	"net"
	"sync"
)

var relayCopyBufferSize = 32 * 1024

type readerOnly struct{ io.Reader }

type writerOnly struct{ io.Writer }

func copyRelayBuffer(dst io.Writer, src io.Reader, size int) {
	_, _ = io.CopyBuffer(writerOnly{dst}, readerOnly{src}, make([]byte, size))
}

func relayConns(left, right net.Conn) {
	var wg sync.WaitGroup
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		copyRelayBuffer(dst, src, relayCopyBufferSize)
		if tcp, ok := dst.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}

	wg.Add(2)
	go copyHalf(left, right)
	go copyHalf(right, left)
	wg.Wait()
}
```

- [ ] **Step 3: Verify the new regression and existing lifecycle**

Run:

```bash
gofmt -w pkg/localproxy/relay.go pkg/localproxy/relay_buffer_test.go
go test ./pkg/localproxy -run '^TestCopyRelayBufferUsesRequestedSizeAndSuppressesFastPaths$' -count=1
go test ./pkg/localproxy -run '^(TestProxyBenchSinkCleanupClosesAcceptedConnections|TestDialProxyBenchHandshakeTimeout|TestProxyOutRelayHalfClose|TestProxyOutRelayCancellationStopsWorkers|TestProxyOutConnectFailure|TestProxyOutWorkersTerminateAfterClientClose)$' -count=1
go test ./pkg/localproxy -count=1
```

Expected: every command exits 0. The new test proves a 16-byte buffer is used and neither fast path is called.

- [ ] **Step 4: Verify and commit**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/localproxy/relay.go pkg/localproxy/relay_buffer_test.go
git diff --cached --check
git commit -m "test: add explicit relay buffer primitive"
```

---

### Task 2: Candidate Harness and Alternating A/B Runner

**Files:**
- Create: `pkg/localproxy/relay_buffer_experiment_test.go`
- Create: `hack/perf/relay_buffer_ab.sh`
- Create: `hack/perf/relay_buffer_select.py`
- Create: `hack/perf/relay_buffer_regression.py`
- Modify: `docs/superpowers/plans/2026-12-13-localproxy-relay-buffer.md`

**Interfaces:**
- Test-only input: `KUBEVPN_BENCH_RELAY_BUFFER_SIZE=16|32|64|128|256|512` (KiB).
- Raw result sets: `.superpowers/relay-buffer/<candidate>/{control,candidate}-<pair>.txt`, each headed by source Git revision and accepted fixture path/blob.
- Throughput timing: `{control,candidate}-<pair>-throughput-<1..8>.time.txt`; Connect timing: `{control,candidate}-<pair>-connect.time.txt`.
- Matrix evidence: `.superpowers/relay-buffer/provenance.txt` and `timewait.log`.
- Selection output: `SELECTED_BUFFER_KIB=0` or one allowed candidate, published atomically only after a successful selection.

- [ ] **Step 1: Add the test-only benchmark adapter**

Create `pkg/localproxy/relay_buffer_experiment_test.go`:

```go
package localproxy

import (
	"os"
	"strconv"
	"testing"
)

func setRelayBufferBenchmarkSize(b *testing.B) {
	b.Helper()
	raw := os.Getenv("KUBEVPN_BENCH_RELAY_BUFFER_SIZE")
	kib, err := strconv.Atoi(raw)
	if err != nil {
		b.Fatalf("invalid KUBEVPN_BENCH_RELAY_BUFFER_SIZE %q: %v", raw, err)
	}
	switch kib {
	case 16, 32, 64, 128, 256, 512:
	default:
		b.Fatalf("unsupported relay buffer size %d KiB", kib)
	}
	previous := relayCopyBufferSize
	relayCopyBufferSize = kib * 1024
	b.Cleanup(func() { relayCopyBufferSize = previous })
}

func BenchmarkRelayBufferThroughput(b *testing.B) {
	setRelayBufferBenchmarkSize(b)
	BenchmarkProxyOutThroughput(b)
}

func BenchmarkRelayBufferConnect(b *testing.B) {
	setRelayBufferBenchmarkSize(b)
	BenchmarkProxyOutConnect(b)
}
```

Run:

```bash
gofmt -w pkg/localproxy/relay_buffer_experiment_test.go
KUBEVPN_BENCH_RELAY_BUFFER_SIZE=32 go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkRelayBuffer(Throughput|Connect)$' -benchtime=10x -count=1
```

Expected: all 12 nested sub-benchmarks pass.

- [ ] **Step 2: Add the phased, provenance-checked runner**

Implement `hack/perf/relay_buffer_ab.sh` with these behaviors:

- Delete `.superpowers/relay-buffer-selection.txt`, `.superpowers/selected-buffer-kib.txt`, and the raw-results directory before any prerequisite can fail. Keep the candidates fixed at 16/64/128/256/512 KiB and the control at 32 KiB.
- Default to five alternating pairs. `RELAY_BUFFER_PAIRS` may request a larger integer block for order-sensitivity investigation; values below five are invalid.
- Read the accepted fixture blob from `2026-12-12-localproxy-performance-baseline-fixture.txt`, record `source_git_revision`, `fixture_path`, and `fixture_git_blob` in every pair file, and write `provenance.txt`. Recheck Git revision and fixture blob before and after every benchmark command and at matrix end; any mid-matrix change aborts the run.
- Run every Throughput variant before any Connect variant. Preserve control-first odd pairs and candidate-first even pairs in both phases.
- Measure each of the eight Throughput scenarios in its own `go test` invocation so external CPU time is attributable to exactly one row. On macOS use `/usr/bin/time -l -o <time-file>`; elsewhere use the documented `/usr/bin/time -p -o <time-file>` fallback. Both formats record user and sys seconds.
- Append all eight Throughput rows and four fixed-200x Connect rows to the required pair file. Retain each Throughput scenario's time sidecar, one Connect time sidecar per result set, and the matrix `timewait.log`.
- Before every Connect invocation, poll TIME_WAIT with a bounded condition loop (`RELAY_BUFFER_TIME_WAIT_TIMEOUT`, default 120 seconds) until it is at most 10. Never run a later Throughput after Connect sockets have been created.
- Write selector output to a raw temporary file and move it to the official selection path only after the selector succeeds.

Run:

```bash
bash -n hack/perf/relay_buffer_ab.sh
```

Expected: syntax check exits 0. Do not run the matrix in this task.

- [ ] **Step 3: Add the deterministic fail-closed selector**

Implement `hack/perf/relay_buffer_select.py` with these behaviors:

- Discover every numbered `control-N.txt`/`candidate-N.txt` pair, reject zero-padded duplicate aliases instead of collapsing them, require matching sets with at least five pairs, and include all supplemental pairs in medians, direction checks, regression gates, and benchstat.
- Require exactly the eight Throughput and four Connect fixture rows in every arm of every pair. Throughput requires iterations, `ns/op`, `MB/s`, `B/op`, and `allocs/op`; Connect additionally requires p95 and p99 and exactly 200 iterations. Missing, duplicate, or unexpected rows, missing metrics, and 10x Connect smoke evidence are fatal.
- Parse both macOS (`<real> real <user> user <sys> sys`) and POSIX (`real`/`user`/`sys` on separate lines) time output. For each Throughput row compute `benchmark_bytes = iterations * ns/op * MB/s * 1e-3` and `CPU_per_byte = (user_seconds + sys_seconds) / benchmark_bytes`. Missing or invalid timing is fatal.
- Rebuild `control.txt` and `candidate.txt` from the numbered pair files with truncating writes on every selector invocation. Never append to an existing aggregate.
- Strip the `Benchmark` prefix for the benchstat primary-row lookup, and read its p-value only from the exact primary row inside the `B/s` or `MB/s` table; never use a `sec/op`, `B/op`, `allocs/op`, or other table. Require at least 80% strictly improved pairs, primary median gain of at least 10%, and `p < 0.05`.
- Enforce the 5% median regression budget on every Throughput `MB/s` and CPU/byte row and every Connect p99, `B/op`, and `allocs/op` row. Exactly 5% is allowed. A zero primary control median is invalid; a non-throughput zero-to-positive median is a rejected regression, while zero-to-zero is allowed.
- Require identical source revision and accepted fixture blob provenance across every result set and candidate. Reject missing, malformed, incorrect, or mid-matrix provenance.
- Select the smallest passing candidate whose absolute primary median is at least 98% of the best passing primary median. Emit zero if no candidate passes.

- [ ] **Step 4: Add focused synthetic regressions**

Create `hack/perf/relay_buffer_regression.py`. Use complete synthetic 12-row result sets and a fake benchstat that emits `RelayBufferThroughput/...` without the `Benchmark` prefix. Cover:

- normalized primary p-value extraction from only the exact `B/s` or `MB/s` table row, including the real `B/s` header and multi-table cases where `sec/op` and throughput significance are inverted;
- complete evidence acceptance, every missing Throughput/Connect row or required metric, and rejection of 10x Connect smoke rows;
- macOS and POSIX time parsing, missing CPU evidence, CPU/byte regression above 5%, and the exact 5% boundary;
- invalid zero primary control evidence, rejected non-throughput zero-to-positive medians, and allowed zero-to-zero medians;
- idempotent selector reruns with unchanged aggregates, p-values, and sample counts;
- supplemental-pair medians, direction checks, and benchstat observations, plus fewer-than-five, unmatched, and zero-padded duplicate-alias pairs;
- absolute-median smallest-near-best selection with different control baselines;
- stale selection cleanup after an injected early runner failure;
- behavioral phase separation with 400 controlled Throughput workloads before 50 controlled Connect workloads, a fresh `TIME_WAIT <= 10` observation before every Connect, short bounded-poll retry/timeout cases, and eight matching time sidecars per Throughput result set;
- execution of the Task 3 archive snippet against a synthetic tree, requiring `timewait.log` and arbitrary evidence sidecars while excluding only generated aggregate files and directories;
- missing/incorrect provenance and mid-matrix source revision changes.

Run:

```bash
python3 hack/perf/relay_buffer_regression.py -v
```

Expected: all synthetic tests pass without running the formal matrix or contacting a cluster.

- [ ] **Step 5: Verify and commit the corrected experiment harness**

```bash
KUBEVPN_BENCH_RELAY_BUFFER_SIZE=32 go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkRelayBuffer(Throughput|Connect)$' -benchtime=10x -count=1
python3 hack/perf/relay_buffer_regression.py -v
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/localproxy/relay_buffer_experiment_test.go \
  hack/perf/relay_buffer_ab.sh hack/perf/relay_buffer_select.py \
  hack/perf/relay_buffer_regression.py \
  docs/superpowers/plans/2026-12-13-localproxy-relay-buffer.md
git diff --cached --check
git commit -m "test: harden relay buffer ab experiment"
```

Expected: adapter smoke passes all 12 nested sub-benchmarks, all synthetic regressions pass, and the full verification loop exits 0. The formal matrix remains unexecuted.

---

### Task 3: Execute Matrix and Apply the Selection Gate

**Files:**
- Uses: `hack/perf/relay_buffer_ab.sh` and `hack/perf/relay_buffer_select.py`
- Creates: `.superpowers/relay-buffer-selection.txt`
- Creates or updates: `docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-results.txt`
- Creates: `docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-raw.txt`

**Interfaces:**
- Consumes: the 16/64/128/256/512 KiB candidate matrix and 32 KiB control.
- Produces: `SELECTED_BUFFER_KIB` consumed by Task 4.

- [ ] **Step 1: Install and record benchstat**

```bash
go install golang.org/x/perf/cmd/benchstat@latest
go version -m "$(command -v benchstat)" > .superpowers/benchstat-version.txt
```

Expected: `benchstat` is available on PATH and its module version is recorded.

- [ ] **Step 2: Run the complete alternating matrix without competing work**

```bash
hack/perf/relay_buffer_ab.sh
cp .superpowers/relay-buffer-selection.txt \
  docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-results.txt
python3 - <<'PY'
from pathlib import Path
root = Path('.superpowers/relay-buffer')
out = Path('docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-raw.txt')
with out.open('w') as stream:
    for path in sorted(root.rglob('*')):
        if not path.is_file() or path.name in {'control.txt', 'candidate.txt'}:
            continue
        stream.write(f'===== {path.relative_to(root)} =====\n')
        stream.write(path.read_text())
PY
```

Expected: all 50 Throughput result sets (eight separately timed scenario invocations each) complete before any of the 50 fixed-200x Connect invocations. Every candidate has at least five matched control/candidate pairs. The raw archive includes every evidence file regardless of extension, including all time sidecars and `provenance.txt`/`timewait.log`; it excludes only generated `control.txt`/`candidate.txt` aggregates and directory entries. Exactly one selection line is produced, and no benchmark failure is converted into a passing candidate.

- [ ] **Step 3: Check selection and fixture integrity**

```bash
selected="$(python3 - <<'PY'
from pathlib import Path
lines = Path('.superpowers/relay-buffer-selection.txt').read_text().splitlines()
selected = [line for line in lines if line.startswith('SELECTED_BUFFER_KIB=')]
assert len(selected) == 1
print(selected[0].split('=', 1)[1])
PY
)"
printf '%s\n' "$selected" > .superpowers/selected-buffer-kib.txt
git status --porcelain -- pkg/localproxy/relay_bench_test.go
actual_blob="$(git hash-object pkg/localproxy/relay_bench_test.go)"
expected_blob="$(python3 - <<'PY'
from pathlib import Path
for line in Path('docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt').read_text().splitlines():
    if line.startswith('fixture_git_blob='):
        print(line.split('=', 1)[1])
PY
)"
test "$actual_blob" = "$expected_blob"
```

Expected: one selection value and an unchanged accepted fixture blob.

- [ ] **Step 4: Commit the raw selection summary**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-results.txt \
  docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-raw.txt
git diff --cached --check
git commit -m "docs: record relay buffer ab results"
```

---

### Task 4: Retain One Candidate or Roll Back

**Files:**
- Modify: `pkg/localproxy/relay.go`
- Delete: `pkg/localproxy/relay_buffer_experiment_test.go`
- Retain when a candidate passes: `pkg/localproxy/relay_buffer_test.go`
- Modify: `docs/21-local-proxy.md`
- Modify: `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt`
- Modify: `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt`

**Interfaces:**
- Consumes: `.superpowers/selected-buffer-kib.txt`.
- Final production state: one `const relayCopyBufferSize`, no environment/candidate hook; or the original `io.Copy` implementation when selection is zero.

- [ ] **Step 1: Apply the selection mechanically**

```bash
selected="$(command cat .superpowers/selected-buffer-kib.txt)"
if test "$selected" = 0; then
  git checkout 68d42ab841 -- pkg/localproxy/relay.go
  rm pkg/localproxy/relay_buffer_experiment_test.go pkg/localproxy/relay_buffer_test.go
else
  python3 - "$selected" <<'PY'
from pathlib import Path
import re
import sys
path = Path('pkg/localproxy/relay.go')
text = path.read_text()
size = int(sys.argv[1]) * 1024
text = re.sub(r'var relayCopyBufferSize = 32 \* 1024',
              f'const relayCopyBufferSize = {size}', text)
path.write_text(text)
PY
  rm pkg/localproxy/relay_buffer_experiment_test.go
fi
gofmt -w pkg/localproxy/relay.go
```

Expected: zero restores the original `io.Copy`; nonzero leaves one constant and removes the test-only adapter. No candidate-selection environment hook remains.

- [ ] **Step 2: Verify final production and lifecycle behavior**

```bash
go test ./pkg/localproxy -count=1
go test ./pkg/localproxy -run '^(TestProxyBenchSinkCleanupClosesAcceptedConnections|TestDialProxyBenchHandshakeTimeout|TestProxyOutRelayHalfClose|TestProxyOutRelayCancellationStopsWorkers|TestProxyOutConnectFailure|TestProxyOutWorkersTerminateAfterClientClose)$' -count=1
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOut(Throughput|Connect)$' -benchtime=10x -count=1
```

Expected: all tests and 12 smoke sub-benchmarks pass. A zero selection exercises the original implementation; a nonzero selection exercises the retained fixed-size implementation.

- [ ] **Step 3: Update behavior documentation**

For a nonzero selection, update `docs/21-local-proxy.md` Section 3.6 to state that relay copies use the selected fixed-size heap buffer per direction and reader/writer-only wrappers. For zero, add no production-performance claim; record in the experiment results that the original `io.Copy` remains.

- [ ] **Step 4: Recapture the final fixture baseline**

For a nonzero selection, require initial TIME_WAIT at most 10, then run:

```bash
if test "$selected" != 0; then
  go test ./pkg/localproxy -run '^$' -bench 'BenchmarkProxyOutThroughput$' \
    -benchmem -benchtime=2s -count=5 > docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
  go test ./pkg/localproxy -run '^$' -bench 'BenchmarkProxyOutConnect$' \
    -benchmem -benchtime=200x -count=5 >> docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
else
  echo 'zero selection: retain the original baseline without rewriting evidence'
fi
```

For a nonzero selection, update `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt` with the production commit, fixture blob, UTC timestamp, machine, hardware, platform, initial TIME_WAIT, and exact commands. Validate 12 benchmark names × 5 samples, two `PASS` blocks, and zero `FAIL` markers. Zero selection retains the original baseline and companion unchanged.

- [ ] **Step 5: Verify and commit the final decision**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/localproxy/relay.go pkg/localproxy/relay_buffer_test.go \
  pkg/localproxy/relay_buffer_experiment_test.go docs/21-local-proxy.md \
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt \
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt
git diff --cached --check
if git diff --cached --quiet; then
  echo 'no retained production change; rollback already complete'
elif test "$selected" = 0; then
  git commit -m "test: reject relay buffer experiment"
else
  git commit -m "perf: retain measured localproxy relay buffer"
fi
```

Expected: a passing candidate produces one constant and refreshed evidence; zero produces no production behavior change and removes the experiment files in a cleanup commit. Report the selected size or explicit no-retention result, all test results, and remaining real-environment limitations.

## Final Outcome — Zero Selection (2026-12-13)

The approved experiment gates rejected every candidate (16, 64, 128, 256, and 512 KiB), producing the official result `SELECTED_BUFFER_KIB=0`. No buffer candidate is retained. Production relaying is restored byte-for-byte to the original `io.Copy` implementation from `68d42ab841`; the temporary production helper, both Go experiment files, and the three orphaned experiment drivers are removed. The raw result archive and selection results remain as negative evidence.

The accepted localproxy performance baseline, fixture metadata, and benchmark fixture are retained unchanged; no new baseline is captured. This outcome establishes no performance improvement and makes no production-performance claim. Real cluster, cross-client, external proxy-out, and SSH scenarios remain NOT VERIFIED.
