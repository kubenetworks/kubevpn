# Wire Read Buffer Experiment Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Test whether bounded read-ahead inside `wire.Conn` improves connect Pod/Service and inter-client throughput without changing framing, allocation, or lifecycle behavior.

**Architecture:** Keep `readDatagram` header/body logic unchanged and introduce a small constructor wrapper around the underlying reader. Go overlays compare direct reads (0) with 4, 16, and 64 KiB `bufio.Reader` capacities in fresh processes, using the same dual-path fixtures and per-path CPU sidecars as the completed netstack experiment.

**Tech Stack:** Go 1.26+, `bufio.Reader`, Go test overlays and benchmarks, `benchstat`, Bash, Python 3 standard library, `/usr/bin/time`.

## Global Constraints

- Control: 0 (direct reader). Candidates: 4, 16, and 64 KiB. Production retains at most one fixed capacity or direct reads.
- Preserve the uint16 frame format, header/body ordering, one allocator call after each complete header, short-read/write behavior, damaged-stream close, and packet ownership.
- No netstack buffer change, public tuning API, CLI flag, environment-controlled production behavior, or wire-format change.
- Both cluster Pod/Service and inter-client paths are mandatory. One path may win only if the other has no regression above 5%; overall completion requires both paths and real-environment verification.
- Require at least five alternating pairs, improvement in at least 80%, primary median improvement of at least 10%, and B/s benchstat `p < 0.05`.
- Multi-flow throughput, short-connection p99, CPU per benchmark byte, `B/op`, and `allocs/op` use a 5% regression budget. Missing or zero baselines fail closed.
- All Throughput runs finish before Connect runs. Every fixed-200x Connect run starts only after a bounded poll reaches TIME_WAIT <= 10.
- Verification is compile-first: `go build ./...` runs FIRST, before `go vet`, tests, or any other verification command. After every change and before every commit, run `go build ./...`, `go vet ./pkg/...`, `go test ./pkg/...`, and `make ut-compile` in that order.

---

### Task 1: Constructor Read Buffer with Framing Regression

**Files:**
- Modify: `pkg/internal/wire/conn.go:32-44,60-83,204-209`
- Create: `pkg/internal/wire/read_buffer_test.go`

**Interfaces:**
- Produces: `const wireReadBufferSize = 64 * 1024` and `newWireReader(conn net.Conn) io.Reader`.
- `wireReadBufferSize == 0` selects direct reads and is used only by the control overlay.

- [ ] **Step 1: Write the failing regression**

Create `pkg/internal/wire/read_buffer_test.go`:

```go
package wire

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestWireReaderPreservesBufferedFrameSequence(t *testing.T) {
	var stream bytes.Buffer
	for _, payload := range [][]byte{[]byte("first"), []byte("second-frame")} {
		var header [2]byte
		binary.BigEndian.PutUint16(header[:], uint16(len(payload)))
		stream.Write(header[:])
		stream.Write(payload)
	}
	reader := newWireReaderSize(&stream, 64*1024)
	for _, expected := range []string{"first", "second-frame"} {
		header := make([]byte, 2)
		if _, err := io.ReadFull(reader, header); err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, int(binary.BigEndian.Uint16(header)))
		if _, err := io.ReadFull(reader, payload); err != nil {
			t.Fatal(err)
		}
		if string(payload) != expected {
			t.Fatalf("payload = %q, expected %q", payload, expected)
		}
	}
}

func TestWireReaderControlUsesDirectConnection(t *testing.T) {
	if newWireReaderSize(nil, 0) != nil {
		t.Fatal("unreachable: nil direct reader must remain nil")
	}
}
```

The second test is a compile-time guard for the control helper, not a runtime nil-connection dial.

Run:

```bash
go test ./pkg/internal/wire -run '^(TestWireReaderPreservesBufferedFrameSequence|TestWireReaderControlUsesDirectConnection)$' -count=1
```

Expected: compilation FAIL because `newWireReaderSize` is undefined.

- [ ] **Step 2: Add the minimal reader wrapper**

In `pkg/internal/wire/conn.go`, add `bufio` to imports and these definitions:

```go
const wireReadBufferSize = 64 * 1024

func newWireReaderSize(reader io.Reader, size int) io.Reader {
	if size == 0 {
		return reader
	}
	return bufio.NewReaderSize(reader, size)
}

func newWireReader(conn net.Conn) io.Reader {
	return newWireReaderSize(conn, wireReadBufferSize)
}
```

Add `reader io.Reader` to `Conn`. Initialize it in both constructors:

```go
c := &Conn{ctx: ctx, Conn: conn, reader: newWireReader(conn), cancelDone: make(chan struct{})}
```

and:

```go
return &Conn{ctx: ctx, Conn: conn, reader: newWireReader(conn), fault: beforeClose}
```

Change only `readDatagram(c.Conn, allocate)` to `readDatagram(c.reader, allocate)`. Keep all write, close, allocator, and lock behavior unchanged.

- [ ] **Step 3: Verify framing and direct-control behavior**

Remove `TestWireReaderControlUsesDirectConnection` and replace it with:

```go
func TestWireReaderControlUsesDirectConnection(t *testing.T) {
	conn := &bytes.Buffer{}
	if got := newWireReaderSize(conn, 0); got != conn {
		t.Fatalf("direct reader = %T, expected original *bytes.Buffer", got)
	}
}
```

Run:

```bash
gofmt -w pkg/internal/wire/conn.go pkg/internal/wire/read_buffer_test.go
go test ./pkg/internal/wire -count=1
go test ./pkg/tunnel -run '^(TestCrossClient|TestInterClient|TestPacket|TestRoute)' -count=1
```

Expected: all pass. Existing wire short-read/write and allocator tests must remain green.

- [ ] **Step 4: Verify and commit**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/internal/wire/conn.go pkg/internal/wire/read_buffer_test.go
git diff --cached --check
git commit -m "test: add wire connection read buffer"
```

---

### Task 2: Dual-Path Overlay Runner

**Files:**
- Create: `hack/perf/wire_buffer_ab.sh`
- Reuses: `pkg/tunnel/netstack_buffer_bench_test.go` and `pkg/tunnel/xclient_throughput_test.go` without modification.

**Interfaces:**
- Control overlay: `wireReadBufferSize = 0`.
- Candidate overlays: 4096, 16384, and 65536 bytes.
- Evidence root: `.superpowers/wire-read-buffer`.

- [ ] **Step 1: Derive the hardened dual-path runner**

Create the runner from the reviewed netstack runner:

```bash
git show cca0b8b008763751c9a46b1da1ad3a6788fed1d8:hack/perf/netstack_buffer_ab.sh \
  > hack/perf/wire_buffer_ab.sh
python3 - <<'PY'
from pathlib import Path
path = Path('hack/perf/wire_buffer_ab.sh')
text = path.read_text()
text = text.replace('.superpowers/netstack-buffer', '.superpowers/wire-read-buffer')
text = text.replace('source = Path(\'pkg/tunnel/internal/netstack/tcp.go\')', "source = Path('pkg/internal/wire/conn.go')")
text = text.replace("needle = 'const netstackCopyBufferSize = 64 * 1024'", "needle = 'const wireReadBufferSize = 64 * 1024'")
text = text.replace('const netstackCopyBufferSize = {size}', 'const wireReadBufferSize = {size}')
text = text.replace('for candidate in 16 32 128 256 512; do', 'for candidate in 4 16 64; do')
# The control for wire is direct reading, not a 64 KiB bufio.Reader.
text = text.replace('run_throughput "$candidate" control 64 "$pair"', 'run_throughput "$candidate" control 0 "$pair"')
text = text.replace('run_connect "$candidate" control 64 "$pair"', 'run_connect "$candidate" control 0 "$pair"')
text = text.replace('netstack buffer constant not found exactly once', 'wire buffer constant not found exactly once')
path.write_text(text)
PY
chmod +x hack/perf/wire_buffer_ab.sh
bash -n hack/perf/wire_buffer_ab.sh
```

Expected: candidates are 4/16/64 KiB, every control invocation uses size 0, and all dual-path result/sidecar/provenance logic remains intact.

- [ ] **Step 2: Verify overlay replacement without running the matrix**

```bash
python3 - <<'PY'
from pathlib import Path
import json
source = Path('pkg/internal/wire/conn.go')
text = source.read_text()
needle = 'const wireReadBufferSize = 64 * 1024'
assert text.count(needle) == 1
for size in (0, 4096, 16384, 65536):
    changed = text.replace(needle, f'const wireReadBufferSize = {size}')
    assert changed != text
print('wire overlay variants: PASS')
PY

go test ./pkg/internal/wire -count=1
go test ./pkg/tunnel -run '^$' \
  -bench 'BenchmarkNetstackBuffer(Cluster|InterClient)(Modes|MixedModes|Connect)$' -benchtime=10x -count=1
```

Expected: three candidate replacements are valid and all 24 fixture scenarios pass with the default 64 KiB constructor buffer.

- [ ] **Step 3: Verify and commit the runner**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add hack/perf/wire_buffer_ab.sh
git diff --cached --check
git commit -m "test: add wire read buffer ab runner"
```

---

### Task 3: Execute and Select the Wire Experiment

**Files:**
- Uses: `hack/perf/wire_buffer_ab.sh`
- Creates: `docs/superpowers/specs/2026-12-14-wire-read-buffer-results.txt`
- Creates: `docs/superpowers/specs/2026-12-14-wire-read-buffer-raw.txt`
- Creates: `.superpowers/wire-read-buffer-selected.txt`

**Interfaces:**
- Produces one selection: `0`, `4096`, `16384`, or `65536` bytes.

- [ ] **Step 1: Run the complete matrix without competing work**

```bash
export PATH="$(go env GOPATH)/bin:$PATH"
hack/perf/wire_buffer_ab.sh
```

Expected: 30 matched path pairs (three candidates × five pairs × two paths), 60 path-specific result sets with 12 scenarios each, and 30 fixed-200x Connect invocations. Every candidate has five matched pairs and per-path B/s benchstat reports.

- [ ] **Step 2: Validate and calculate both paths**

For every result set:

- Require 12 rows: eight Modes, two MixedModes, and two Connect.
- Require every Connect row to have exactly 200 iterations and p95/p99, B/op, and allocs/op.
- Require consistent source revision and fixture blob, no `FAIL` or `panic`, and all time sidecars.
- Compute primary medians and direction from `BenchmarkNetstackBufferClusterModes/TLS/stats=on/cluster/flows=1` and `BenchmarkNetstackBufferInterClientModes/TLS/stats=on/crossclient/flows=1`.
- Use only the B/s benchstat table for significance. Compute CPU/byte independently for each path from its Throughput and Connect sidecars.

Apply the same retention rules as the approved dual-path design: at least one path must gain >=10% with >=4/5 pairs and p<0.05; the other path and all multi-flow/short/CPU/allocation budgets must remain within 5%. If several candidates pass, select the smallest absolute primary median within 98% of the best passing median. If none passes, select zero.

Write one integer to `.superpowers/wire-read-buffer-selected.txt` and per-path calculations plus every rejection reason to `docs/superpowers/specs/2026-12-14-wire-read-buffer-results.txt`.

- [ ] **Step 3: Archive all evidence and commit**

```bash
python3 - <<'PY'
from pathlib import Path
root = Path('.superpowers/wire-read-buffer')
out = Path('docs/superpowers/specs/2026-12-14-wire-read-buffer-raw.txt')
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
git add docs/superpowers/specs/2026-12-14-wire-read-buffer-results.txt \
  docs/superpowers/specs/2026-12-14-wire-read-buffer-raw.txt
git diff --cached --check
git commit -m "docs: record wire read buffer ab results"
```

Expected: every overlay, path result, time sidecar, benchstat report, provenance, and TIME_WAIT log is archived; only generated aggregates are excluded.

---

### Task 4: Retain One Read Capacity or Restore Direct Reads

**Final outcome (2026-12-14): SELECT 0.** Independent review confirmed that no candidate met the primary retention gate, so no fixed read-ahead capacity qualifies. The final state restores the original direct `c.Conn` reads byte-for-byte from `50c068b3c5`, removes the temporary reader regression test and overlay runner, and retains the dual-path mixed/connect fixtures as reusable regression coverage. The original tunnel baseline and all negative A/B evidence, including `ordering.csv`, remain unchanged. No production performance improvement is claimed; real cluster, real inter-client, port-forward, SSH, and other real-environment performance validation remain NOT VERIFIED.

**Files:**
- Modify or restore: `pkg/internal/wire/conn.go`
- Delete after decision: `hack/perf/wire_buffer_ab.sh`
- Retain on nonzero: `pkg/internal/wire/read_buffer_test.go`
- Delete on zero: `pkg/internal/wire/read_buffer_test.go`
- Modify when retained: `docs/01-network-architecture.md`, `docs/18-gvisor-network-stack.md`, and the final tunnel baseline.

**Interfaces:**
- Consumes: `.superpowers/wire-read-buffer-selected.txt`.
- Final state: one fixed read-ahead capacity or original direct reads.

- [x] **Step 1: Apply the selection**

```bash
selected="$(command cat .superpowers/wire-read-buffer-selected.txt)"
if test "$selected" = 0; then
  git checkout 50c068b3c5 -- pkg/internal/wire/conn.go
  rm pkg/internal/wire/read_buffer_test.go
else
  python3 - "$selected" <<'PY'
from pathlib import Path
import sys
path = Path('pkg/internal/wire/conn.go')
text = path.read_text()
old = 'const wireReadBufferSize = 64 * 1024'
assert text.count(old) == 1
path.write_text(text.replace(old, f'const wireReadBufferSize = {sys.argv[1]}'))
PY
fi
rm hack/perf/wire_buffer_ab.sh
gofmt -w pkg/internal/wire/conn.go
```

Expected: zero restores the original direct `c.Conn` read; nonzero retains one fixed `bufio.Reader` capacity. No overlay runner remains.

- [x] **Step 2: Verify final framing and dual paths**

```bash
go build ./...
go test ./pkg/internal/wire -count=1
go test ./pkg/tunnel -count=1
go test ./pkg/tunnel -run '^$' \
  -bench 'BenchmarkNetstackBuffer(Cluster|InterClient)(Modes|MixedModes|Connect)$' -benchtime=10x -count=1
go test ./pkg/localproxy -count=1
```

Expected: all wire, tunnel, localproxy, and 24 dual-path smoke scenarios pass.

- [x] **Step 3: Update documentation and baseline**

For nonzero, document the fixed read-ahead capacity and its framing invariants in `docs/01-network-architecture.md` and `docs/18-gvisor-network-stack.md`, then recapture the tunnel five-sample baseline with the final fixture:

```bash
go test ./pkg/tunnel -run '^$' \
  -bench 'Benchmark(CrossClientModes|CrossClientMixedModes|ClientDataPath)$' \
  -benchmem -benchtime=2s -count=5 \
  > docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt
```

Validate 26 existing benchmark names × 5 samples and zero `FAIL`. Zero preserves the original baseline and adds no performance claim.

- [x] **Step 4: Verify and commit the decision**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git add pkg/internal/wire/conn.go pkg/internal/wire/read_buffer_test.go \
  hack/perf/wire_buffer_ab.sh docs/01-network-architecture.md docs/18-gvisor-network-stack.md \
  docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt \
  docs/superpowers/plans/2026-12-14-wire-read-buffer.md
git diff --cached --check
if test "$selected" = 0; then
  git commit -m "test: reject wire read buffer experiment"
else
  git commit -m "perf: retain measured wire read buffer"
fi
```

Expected: zero produces no production behavior change and removes experiment code. Nonzero retains one fixed read capacity and refreshed evidence. Report cluster and inter-client separately; do not claim overall completion until both paths and real environments pass.
