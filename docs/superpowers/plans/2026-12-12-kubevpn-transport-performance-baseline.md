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
- Create `hack/perf/real_matrix_regression.py`: executable local-only runner, evidence-batch, launch-signal, and scope regressions.
- Create `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt`: final fixture revision/blob and baseline capture provenance.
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

Use the authoritative checked-in fixture at `pkg/localproxy/relay_bench_test.go`; do not recreate it from a duplicated Markdown listing. The fixture includes the real-listener lifecycle integration tests, bounded handshake deadlines, accepted-connection registration, and idempotent sink cleanup. Any fixture change must be made in that Go file with focused red/green evidence before recapturing either baseline.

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

Expected: `PASS`, including `TestProxyBenchSinkCleanupClosesAcceptedConnections`, real-listener half-close/connect-failure/client-close worker termination, and bounded handshake coverage; `TestProxyOutE2ECase` may skip only because its explicit real-cluster environment gate is unset.

**Lifecycle cancellation resolution (separately authorized follow-up):** `TestProxyOutRelayCancellationStopsWorkers` originally failed against both real protocols because listener cancellation left one destination connection and relay worker in each protocol. The unmodified RED fixture and output remain preserved as `.superpowers/sdd/relay_cancellation_red_fixture.go.txt` and `.superpowers/sdd/cancellation-fix-red.txt`. The follow-up is intentionally limited to `context.AfterFunc` cancellation callbacks in the SOCKS5 and HTTP CONNECT handlers: the accepted client connection is closed on cancellation from handler entry, and the destination connection is closed after a successful `Connector.Connect`. Both callbacks are stopped on handler return; existing deferred closes and relay half-close behavior remain unchanged. The checked-in test now passes for both protocols, with GREEN output in `.superpowers/sdd/cancellation-fix-green.txt`; cancellation coverage is a required lifecycle gate, not a skip or a performance optimization.

The benchmark server wraps its listener and accepted connections so every accepted-client `Close` unregisters idempotently under the listener mutex. Cancellation stops the listener without running the full cleanup path, and the test requires destination and accepted-client counts to reach zero together. Removing only the SOCKS5 accepted-client callback while retaining its destination callback produces the preserved RED result `0 destination connections and 1 accepted client connections` (`.superpowers/sdd/cancellation-fix-review-red.txt`); restoring the exact production file produces both-protocol GREEN (`.superpowers/sdd/cancellation-fix-review-green.txt`). Full `Stop` remains idempotent and closes any accepted connections only as cleanup after the assertions.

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
- Consumes optional environment variables: `PROXY_URL`, `RUNS` (default `5`), `FLOWS` (default `1`), `EXPECTED_PAYLOAD_BYTES` (default `0`, meaning no fixed-size assertion), `CLUSTER_CONTEXT` (default `not-applicable`), `RTT_MS` (default `0`), `TLS`/`OBFUSCATION` (default `not-applicable`), `MACHINE`, `HARDWARE`, `KUBEVPN_VERSION`, `KUBEVPN_REVISION`, and `PATH_LABEL` (identity fields also default to `not-applicable` for local smoke only).
- Produces: one JSON object per run in an atomically created new `OUTPUT` file. Each row retains scenario, transport, revision, platform, run, flow count, elapsed monotonic `wall_seconds`, individual `request_seconds`, and aggregate throughput; it also records machine model, hardware, measured KubeVPN version/revision, exact path label, Go version, cluster context, finite RTT, expected bytes per flow, freshly observed TLS/obfuscation state, and the exact sanitized command constant. JSON serialization uses `allow_nan=False`.
- Refuses an existing output with exit 2 before any request. Raw curl diagnostics and credential-bearing target/proxy URLs are never printed or written.

- [ ] **Step 1: Add the matrix runner**

Use the authoritative executable at `hack/perf/real-matrix.sh`; do not maintain a second runner listing in this plan. Its executable regressions live in `hack/perf/real_matrix_regression.py` and cover the complete command and metadata contract.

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

- [ ] **Step 4: Run all executable runner and evidence-commit regressions**

Run the checked-in unittest suite from the repository root. Controlled curl/git doubles cover timing, launch failure, and atomic creation; real local HTTP servers cover hostile `.curlrc`, direct proxy suppression, and explicit-proxy `no_proxy` handling. Temporary Git repositories cover strict validation, unrelated staged paths, empty batches, and incremental historical evidence. No test uses a cluster or ambient proxy configuration.

```bash
python3 hack/perf/real_matrix_regression.py
bash -n hack/perf/real-matrix.sh
```

Expected: every unittest passes and Bash syntax exits 0. The suite requires exact sanitized-command equality under `PYTHONOPTIMIZE=1`, finite RTT/strict JSON, bounded child termination/reaping, explicit current-batch paths, and current-`HEAD` revision checks for every new or non-`HEAD`-identical evidence file.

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
- Create: `docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt`
- Create: `docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt`
- Uses: `pkg/localproxy/relay_bench_test.go`
- Uses: existing `pkg/tunnel/client_data_path_bench_test.go` and `pkg/tunnel/xclient_throughput_test.go`

**Interfaces:**
- Consumes: the two benchmark entry points from Task 1 and the existing tunnel benchmark entry points.
- Produces: raw five-sample outputs used as the frozen A/B baseline for any later production plan.

- [ ] **Step 1: Capture the localproxy baseline without competing heavyweight work**

After all fixture changes are committed, recapture both benchmark families from that identical final fixture. Refuse an uncommitted fixture diff, record its Git revision and blob before either run, and verify the blob is unchanged afterward. The output file is recreated by the Throughput command, so no older Connect samples can survive. Each short operation creates two TCP connections; fixed iterations avoid macOS ephemeral-port exhaustion caused by time-driven calibration.

```bash
set -o pipefail
fixture=pkg/localproxy/relay_bench_test.go
if [[ -n "$(git status --porcelain -- "$fixture")" ]]; then
  echo 'baseline capture requires a committed fixture with no staged or unstaged changes' >&2
  exit 2
fi
fixture_revision="$(git log -1 --format=%H -- "$fixture")"
fixture_blob="$(git hash-object "$fixture")"
baseline_revision="$(git rev-parse HEAD)"
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOutThroughput$' \
  -benchmem -benchtime=2s -count=5 \
  2>&1 | tee docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
for _ in {1..120}; do
  initial_time_wait="$(netstat -an -p tcp | awk '$6 == "TIME_WAIT" {n++} END {print n+0}')"
  ((initial_time_wait <= 10)) && break
  sleep 1
done
((initial_time_wait <= 10))
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOutConnect$' \
  -benchmem -benchtime=200x -count=5 \
  2>&1 | tee -a docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
[[ "$(git hash-object "$fixture")" == "$fixture_blob" ]]
cat >docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt <<EOF
fixture_path=$fixture
fixture_git_revision=$fixture_revision
fixture_git_blob=$fixture_blob
baseline_git_revision=$baseline_revision
captured_at_utc=$(date -u +%Y-%m-%dT%H:%M:%SZ)
machine=$(sysctl -n hw.model)
hardware=$(sysctl -n machdep.cpu.brand_string)
platform=$(uname -srm)
initial_time_wait_before_connect=$initial_time_wait
throughput_command=go test ./pkg/localproxy -run '^$' -bench 'BenchmarkProxyOutThroughput$' -benchmem -benchtime=2s -count=5
connect_command=go test ./pkg/localproxy -run '^$' -bench 'BenchmarkProxyOutConnect$' -benchmem -benchtime=200x -count=5
EOF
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
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt \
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
- Every real runner invocation sets `EXPECTED_PAYLOAD_BYTES=67108864`, `CLUSTER_CONTEXT="$KUBE_CONTEXT"`, freshly measured `RTT_MS="$PERF_RTT_MS"`, exact `PATH_LABEL="$PERF_PATH_LABEL"`, and freshly observed non-secret `TLS="$PERF_TLS_STATE"` / `OBFUSCATION="$PERF_OBFUSCATION_STATE"` values. All invocations inherit measured machine/hardware identity and operator-attested CLI version/full build revision.
- Produces: raw JSONL measurements for every available scenario; unavailable scenarios are independently reported as not verified.

Run Steps 1–6 in the same Bash shell so the attested identity and freshly measured path metadata remain explicit. This runbook only observes operator-provided resources and processes: it never builds a binary, executes a KubeVPN inspection command, starts/stops/reconnects a daemon or listener, or creates/adopts/deletes Kubernetes resources.

- [ ] **Step 1: Verify operator prerequisites and measurement provenance**

Before starting, the operator supplies shared identity evidence once and target prerequisites independently. An absent target or transport leaves only its own scenario `NOT VERIFIED`; it must not prevent a later available scenario from running:

- Independent fixed-size 64 MiB HTTP targets: `SERVICE_URL` for Service/proxy-out/SSH, `POD_URL` for Pod, and `CLIENT_B_PAYLOAD_URL` for cross-client. Do not require or reference an unset variable belonging to another scenario.
- One measured KubeVPN binary already built outside this runbook from the intended full checkout revision. The user daemon, root daemon, and active connection are already running. For each proxy-out mode, `PROXY_URL` and `PROXY_LISTENER_PID` identify an already running standalone `kubevpn proxy-out` listener.
- `PERF_KUBEVPN_VERSION`, `PERF_USER_DAEMON_VERSION`, `PERF_ROOT_DAEMON_VERSION`, and `PERF_KUBEVPN_REVISION`: operator-supplied CLI/daemon versions and full build revision. These are **operator attestations, not cryptographically verified runtime revision evidence**. Never execute the binary or a daemon RPC to obtain them during measurement.
- `PERF_KUBEVPN_PROCESS_PIDS`: a comma-delimited list containing the actual user/root daemon PIDs. Listener identity is recorded separately per proxy mode. Every PID must name a running KubeVPN process; `ps` proves observed liveness/arguments, not executable revision.
- `PERF_PROVENANCE_LOG` and `PERF_BUILD_PROVENANCE_LOG`: distinct absolute paths outside the checkout. The first is writable and receives fresh scenario records. The second is a readable, build-time operator attestation with exactly the fields below. `empty` means the corresponding command produced no bytes **at build time**, before any source restoration:
  - `format=kubevpn-build-operator-attestation-v1`, `attestation=operator-supplied-not-cryptographically-verified`, and `built_at_utc=<UTC timestamp>`.
  - `build_checkout_revision=<full HEAD>`, `build_source_status_porcelain=empty`, `build_source_diff=empty`, `build_source_diff_cached=empty`, `build_source_untracked_files=empty`, and `build_source_ignored_go_files=empty`.
  - `build_binary_path=<path>`, `build_binary_sha256=<SHA-256>`, `build_binary_revision=<full revision>`, and `build_cli_version=<CLI version>`.
- The remote `KUBE_CONTEXT`, plus freshly inspected non-secret TLS/obfuscation values for each newly active path. Do not use the unreachable default `orbstack` context.

The build log must be produced while the source is in its actual build state, including the outputs of `git status --porcelain --untracked-files=all`, `git diff`, `git diff --cached`, and `git ls-files --others --ignored --exclude-standard -- '*.go'`. A current clean checkout or a restored-source SHA alone does **not** prove a clean historical build; only the build-time log attests to that state. Measurement still rejects a currently dirty checkout and ignored Go source as defense in depth. Record the binary SHA-256/full revision and re-hash the binary before every scenario, but make no claim that these checks verify a running daemon's code.

```bash
set -euo pipefail
export KUBECONFIG=/data/.kube/config
: "${KUBE_CONTEXT:?set the already selected remote cluster context}"
: "${PERF_KUBEVPN_PROCESS_PIDS:?set actual user/root daemon PIDs}"
: "${PERF_PROVENANCE_LOG:?set an absolute scenario provenance log path outside the checkout}"
: "${PERF_BUILD_PROVENANCE_LOG:?set an absolute build-time provenance log path outside the checkout}"
: "${PERF_KUBEVPN_VERSION:?supply the operator-attested CLI version}"
: "${PERF_USER_DAEMON_VERSION:?supply the operator-attested user daemon version}"
: "${PERF_ROOT_DAEMON_VERSION:?supply the operator-attested root daemon version}"
: "${PERF_KUBEVPN_REVISION:?supply the operator-attested full build revision}"
[[ "$PERF_PROVENANCE_LOG" == /* && "$PERF_PROVENANCE_LOG" != "$PWD/"* ]]
[[ "$PERF_BUILD_PROVENANCE_LOG" == /* && "$PERF_BUILD_PROVENANCE_LOG" != "$PWD/"* ]]
[[ "$PERF_PROVENANCE_LOG" != "$PERF_BUILD_PROVENANCE_LOG" ]]
[[ -f "$PERF_BUILD_PROVENANCE_LOG" ]]
: >>"$PERF_PROVENANCE_LOG"
PERF_MEASURED_BINARY=./bin/kubevpn
[[ -x "$PERF_MEASURED_BINARY" ]]
PERF_CHECKOUT_REVISION="$(git rev-parse HEAD)"
if [[ -n "$(git status --porcelain --untracked-files=all)" ]]; then
  echo 'real evidence requires a clean checkout with no tracked or untracked changes' >&2
  exit 2
fi
if [[ -n "$(git ls-files --others --ignored --exclude-standard -- '*.go')" ]]; then
  echo 'real evidence rejects ignored Go source in the measured checkout' >&2
  exit 2
fi
[[ "$PERF_KUBEVPN_REVISION" == "$PERF_CHECKOUT_REVISION" ]]
[[ "$PERF_KUBEVPN_REVISION" =~ ^[0-9a-f]{40}$ ]]
for attested_version in "$PERF_KUBEVPN_VERSION" "$PERF_USER_DAEMON_VERSION" "$PERF_ROOT_DAEMON_VERSION"; do
  [[ -n "$attested_version" && "$attested_version" != unknown && "$attested_version" != not-applicable ]]
done
[[ "$PERF_USER_DAEMON_VERSION" == "$PERF_KUBEVPN_VERSION" ]]
[[ "$PERF_ROOT_DAEMON_VERSION" == "$PERF_KUBEVPN_VERSION" ]]
PERF_BINARY_SHA256="$(shasum -a 256 "$PERF_MEASURED_BINARY" | awk '{print $1}')"
[[ "$PERF_BINARY_SHA256" =~ ^[0-9a-f]{64}$ ]]
python3 - "$PERF_BUILD_PROVENANCE_LOG" "$PERF_MEASURED_BINARY" \
  "$PERF_CHECKOUT_REVISION" "$PERF_BINARY_SHA256" "$PERF_KUBEVPN_VERSION" <<'PY'
from datetime import datetime
from pathlib import Path
import re
import sys

log_name, binary_name, revision, binary_sha, cli_version = sys.argv[1:]

def require(condition, message):
    if not condition:
        raise ValueError(message)

entries = {}
for line in Path(log_name).read_text().splitlines():
    require('=' in line, f'malformed build provenance line: {line!r}')
    key, value = line.split('=', 1)
    require(key and key not in entries, f'duplicate or empty build provenance key: {key}')
    entries[key] = value
required = {
    'format', 'attestation', 'built_at_utc', 'build_checkout_revision',
    'build_source_status_porcelain', 'build_source_diff', 'build_source_diff_cached',
    'build_source_untracked_files', 'build_source_ignored_go_files',
    'build_binary_path', 'build_binary_sha256', 'build_binary_revision', 'build_cli_version',
}
require(set(entries) == required, f'build provenance fields differ: {sorted(set(entries) ^ required)}')
require(entries['format'] == 'kubevpn-build-operator-attestation-v1', 'unknown build attestation format')
require(entries['attestation'] == 'operator-supplied-not-cryptographically-verified', 'invalid attestation label')
datetime.strptime(entries['built_at_utc'], '%Y-%m-%dT%H:%M:%SZ')
for field in (
    'build_source_status_porcelain', 'build_source_diff', 'build_source_diff_cached',
    'build_source_untracked_files', 'build_source_ignored_go_files',
):
    require(entries[field] == 'empty', f'build-time source was not clean: {field}={entries[field]}')
require(entries['build_checkout_revision'] == revision, 'build checkout revision differs from current HEAD')
require(entries['build_binary_revision'] == revision, 'build binary revision differs from current HEAD')
require(re.fullmatch(r'[0-9a-f]{40}', entries['build_binary_revision']) is not None, 'invalid build revision')
require(Path(entries['build_binary_path']).resolve() == Path(binary_name).resolve(), 'build binary path differs')
require(entries['build_binary_sha256'] == binary_sha, 'build binary SHA-256 differs from measured binary')
require(entries['build_cli_version'] == cli_version, 'build CLI version differs from operator attestation')
print('build provenance: operator attestation validated; runtime revision is not cryptographically verified')
PY
PERF_MACHINE="$(sysctl -n hw.model)"
PERF_HARDWARE="$(sysctl -n machdep.cpu.brand_string)"
export MACHINE="$PERF_MACHINE" HARDWARE="$PERF_HARDWARE"
export KUBEVPN_VERSION="$PERF_KUBEVPN_VERSION" KUBEVPN_REVISION="$PERF_KUBEVPN_REVISION"
unset http_proxy https_proxy all_proxy no_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY

record_scenario_provenance() {
  local label="$1"
  local pid process_command current_listener_command
  local current_sha current_revision
  local perf_pids=()
  current_sha="$(shasum -a 256 "$PERF_MEASURED_BINARY" | awk '{print $1}')"
  current_revision="$(git rev-parse HEAD)"
  [[ "$current_sha" == "$PERF_BINARY_SHA256" ]] || return 1
  [[ "$current_revision" == "$PERF_CHECKOUT_REVISION" ]] || return 1
  [[ "$PERF_KUBEVPN_REVISION" == "$current_revision" ]] || return 1
  IFS=',' read -r -a perf_pids <<< "$PERF_KUBEVPN_PROCESS_PIDS"
  ((${#perf_pids[@]} >= 2)) || return 1
  {
    printf 'scenario=%s recorded_at_utc=%s\n' "$label" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf 'identity_basis=operator-attestation-not-cryptographic-runtime-verification\n'
    printf 'build_provenance_log=%s\n' "$PERF_BUILD_PROVENANCE_LOG"
    printf 'binary=%s\nbinary_sha256=%s\ncheckout_revision=%s\nbinary_revision=%s\n' \
      "$PERF_MEASURED_BINARY" "$current_sha" "$current_revision" "$PERF_KUBEVPN_REVISION"
    printf 'cli_version=%s\nuser_daemon_version=%s\nroot_daemon_version=%s\n' \
      "$PERF_KUBEVPN_VERSION" "$PERF_USER_DAEMON_VERSION" "$PERF_ROOT_DAEMON_VERSION"
  } >>"$PERF_PROVENANCE_LOG"
  for pid in "${perf_pids[@]}"; do
    [[ "$pid" =~ ^[0-9]+$ ]] || return 1
    process_command="$(ps -p "$pid" -o command=)" || return 1
    printf 'process_pid=%s process_command=%s\n' "$pid" "$process_command" >>"$PERF_PROVENANCE_LOG"
  done
  if [[ "$label" == proxy-* ]]; then
    [[ "$label" == "${PERF_CONFIRMED_PROXY_LABEL:-}" ]] || return 1
    kill -0 "$PROXY_LISTENER_PID" 2>/dev/null || return 1
    current_listener_command="$(ps -p "$PROXY_LISTENER_PID" -o command=)" || return 1
    [[ "$current_listener_command" == "${PERF_CONFIRMED_PROXY_COMMAND:-}" ]] || return 1
    {
      printf 'operator_confirmation=%s\n' "$PERF_CONFIRMED_PROXY_MODE"
      printf 'listener_pid=%s\nlistener_mode=%s\nlistener_observed_live=true\n' \
        "$PROXY_LISTENER_PID" "$PERF_CONFIRMED_PROXY_MODE"
      printf 'listener_command=%s\n' "$current_listener_command"
    } >>"$PERF_PROVENANCE_LOG"
  fi
  printf 'end_scenario=%s\n\n' "$label" >>"$PERF_PROVENANCE_LOG"
}

validate_proxy_provenance() {
  python3 - "$PERF_PROVENANCE_LOG" "$1" "$2" "$3" "$PERF_BINARY_SHA256" \
    "$PERF_CHECKOUT_REVISION" "$PERF_KUBEVPN_VERSION" "$PERF_USER_DAEMON_VERSION" \
    "$PERF_ROOT_DAEMON_VERSION" "$PERF_BUILD_PROVENANCE_LOG" "${PERF_CONFIRMED_PROXY_COMMAND:-}" <<'PY2'
from pathlib import Path
import os
import re
import shlex
import sys

(log_name, label, mode, pid, binary_sha, revision, cli_version,
 user_version, root_version, build_log, listener_command) = sys.argv[1:]

def require(condition, message):
    if not condition:
        raise ValueError(message)

records = []
current = {}
for line in Path(log_name).read_text().splitlines():
    if not line:
        continue
    require('=' in line, f'malformed scenario provenance line: {line!r}')
    key, value = line.split('=', 1)
    if key == 'end_scenario':
        require(current.get('scenario') == value, 'incomplete or mismatched scenario record')
        records.append(current)
        current = {}
    else:
        require(key not in current or key == 'process_pid', f'duplicate scenario key: {key}')
        current[key] = value
require(not current, 'unterminated scenario provenance record')
matching = [record for record in records if record.get('scenario') == label]
require(matching, f'missing external provenance for {label}')
record = matching[-1]
expected = {
    'identity_basis': 'operator-attestation-not-cryptographic-runtime-verification',
    'build_provenance_log': build_log,
    'binary_sha256': binary_sha,
    'checkout_revision': revision,
    'binary_revision': revision,
    'cli_version': cli_version,
    'user_daemon_version': user_version,
    'root_daemon_version': root_version,
    'operator_confirmation': mode,
    'listener_pid': pid,
    'listener_mode': mode,
    'listener_observed_live': 'true',
    'listener_command': listener_command,
}
for key, value in expected.items():
    require(record.get(key) == value, f'{label}: invalid {key}')
require(re.fullmatch(r'[1-9][0-9]*', record['listener_pid']) is not None, f'{label}: invalid listener PID')
arguments = shlex.split(record['listener_command'])
require('proxy-out' in arguments, f'{label}: listener is not proxy-out')
proxy_index = arguments.index('proxy-out')
require(proxy_index > 0 and os.path.basename(arguments[proxy_index - 1]) == 'kubevpn', f'{label}: invalid executable')
require(('--egress' in arguments) == (mode == 'host-egress'), f'{label}: listener arguments do not prove {mode}')
print(f'{label}: external listener provenance validated as operator attestation')
PY2
}

refresh_path_metadata() {
  local label="$1"
  local url="$2"
  local proxy="${3:-}"
  PERF_PATH_LABEL=''
  PERF_RTT_MS=''
  PERF_TLS_STATE=''
  PERF_OBFUSCATION_STATE=''
  if [[ -z "${OBSERVED_TLS_STATE:-}" || -z "${OBSERVED_OBFUSCATION_STATE:-}" ]]; then
    echo "$label: reinspect the active path and set non-empty TLS/obfuscation state" >&2
    return 1
  fi
  [[ "$OBSERVED_TLS_STATE" != not-applicable ]] || return 1
  [[ "$OBSERVED_OBFUSCATION_STATE" != not-applicable ]] || return 1
  local curl_args=(curl --disable --fail --silent --head --output /dev/null \
    --write-out '%{time_starttransfer}' --max-time 30)
  if [[ -n "$proxy" ]]; then
    curl_args+=(--noproxy '' --proxy "$proxy")
  else
    curl_args+=(--proxy '' --noproxy '*')
  fi
  local rtt_seconds
  rtt_seconds="$("${curl_args[@]}" "$url")" || return 1
  PERF_RTT_MS="$(python3 - "$rtt_seconds" <<'PY3'
import math
import sys
value = float(sys.argv[1]) * 1000
if not math.isfinite(value) or value <= 0:
    raise SystemExit('measured path RTT must be finite and positive')
print(f'{value:.6f}')
PY3
)" || return 1
  PERF_PATH_LABEL="$label"
  PERF_TLS_STATE="$OBSERVED_TLS_STATE"
  PERF_OBFUSCATION_STATE="$OBSERVED_OBFUSCATION_STATE"
  unset OBSERVED_TLS_STATE OBSERVED_OBFUSCATION_STATE
  printf 'path=%s rtt_ms=%s tls=%s obfuscation=%s\n' \
    "$PERF_PATH_LABEL" "$PERF_RTT_MS" "$PERF_TLS_STATE" "$PERF_OBFUSCATION_STATE"
}
```

Expected: current source is clean, the build-time clean-source/ignored-Go attestation matches the unchanged binary SHA/full revision, and operator-supplied CLI/user/root daemon versions agree. This validates internal consistency only; no running daemon revision is cryptographically verified. No KubeVPN command, daemon/listener lifecycle action, or cluster lifecycle action is performed.

- [ ] **Step 2: Measure macOS to Service through the already active port-forward transport**

Inspect the active Service/port-forward connection and refresh RTT/TLS/obfuscation metadata. Record fresh binary and process evidence separately before each of the two scenarios, even though they share the same path. This block is gated only by Service availability:

```bash
measure_service_port_forward() {
  OBSERVED_TLS_STATE="${SERVICE_PORT_FORWARD_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${SERVICE_PORT_FORWARD_OBFUSCATION:-}"
  refresh_path_metadata service-port-forward "$SERVICE_URL" || return 1
  record_scenario_provenance service-port-forward-flows-1 || return 1
  SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  TARGET_URL="$SERVICE_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-1.jsonl \
    hack/perf/real-matrix.sh || return 1
  record_scenario_provenance service-port-forward-flows-8 || return 1
  SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=8 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  TARGET_URL="$SERVICE_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-8.jsonl \
    hack/perf/real-matrix.sh
}
if [[ -z "${SERVICE_URL:-}" ]]; then
  echo 'service: NOT VERIFIED (Service target unavailable)'
elif ! measure_service_port_forward; then
  echo 'service: NOT VERIFIED (Service/port-forward measurement failed)'
fi
```

Expected: each new JSONL contains five successful runs when Service is available. A missing target skips only Service. A failed DNS, connection, timeout, or HTTP result is reported as a failed/not-verified Service measurement without suppressing later independent scenarios.

- [ ] **Step 3: Measure the already running Pod and client-to-client targets**

The operator supplies the target Pod URL directly; this runbook performs no Kubernetes lookup or mutation. Pod and cross-client prerequisites are deliberately separate. If client B is unavailable, record `crossclient: NOT VERIFIED (second client unavailable)` after the Pod attempt; do not skip Pod or substitute the cluster result.

```bash
measure_pod_port_forward() {
  OBSERVED_TLS_STATE="${POD_PORT_FORWARD_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${POD_PORT_FORWARD_OBFUSCATION:-}"
  refresh_path_metadata pod-port-forward "$POD_URL" || return 1
  record_scenario_provenance pod-port-forward || return 1
  SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  TARGET_URL="$POD_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-pod-port-forward-1.jsonl \
    hack/perf/real-matrix.sh
}
if [[ -z "${POD_URL:-}" ]]; then
  echo 'pod: NOT VERIFIED (Pod target unavailable)'
elif ! measure_pod_port_forward; then
  echo 'pod: NOT VERIFIED (Pod/port-forward measurement failed)'
fi

measure_client_b_port_forward() {
  OBSERVED_TLS_STATE="${CLIENT_B_PORT_FORWARD_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${CLIENT_B_PORT_FORWARD_OBFUSCATION:-}"
  refresh_path_metadata client-b-port-forward "$CLIENT_B_PAYLOAD_URL" || return 1
  record_scenario_provenance client-b-port-forward || return 1
  SCENARIO=crossclient TRANSPORT=port-forward RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  TARGET_URL="$CLIENT_B_PAYLOAD_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-crossclient-port-forward-1.jsonl \
    hack/perf/real-matrix.sh
}
if [[ -z "${CLIENT_B_PAYLOAD_URL:-}" ]]; then
  echo 'crossclient: NOT VERIFIED (second client unavailable)'
elif ! measure_client_b_port_forward; then
  echo 'crossclient: NOT VERIFIED (client B measurement failed)'
fi
```

Expected: five successful runs for each available target. Missing targets remain independently `NOT VERIFIED`, produce no empty evidence file, and never abort a later proxy-out or SSH scenario.

- [ ] **Step 4: Measure both already running proxy-out connector modes**

Each mode has its own operator confirmation, live listener PID, and process-argument proof. Only standalone `kubevpn proxy-out` is accepted: cluster-connector must not have `--egress`; host-egress must have the exact `--egress` argument. The second mode requires a new checkpoint and a different listener PID, so one listener cannot be silently relabeled. The runbook never starts, stops, or reaps either listener.

```bash
PERF_LAST_PROXY_LISTENER_PID=''
confirm_proxy_listener() {
  local expected_mode="$1"
  local confirmation listener_command
  printf 'confirm active listener mode by typing %s: ' "$expected_mode"
  read -r confirmation || return 1
  [[ "$confirmation" == "$expected_mode" ]] || { echo 'proxy listener confirmation mismatch' >&2; return 1; }
  [[ "$PROXY_LISTENER_PID" =~ ^[1-9][0-9]*$ ]] || return 1
  if [[ -n "$PERF_LAST_PROXY_LISTENER_PID" && "$PROXY_LISTENER_PID" == "$PERF_LAST_PROXY_LISTENER_PID" ]]; then
    echo 'proxy modes require a new listener PID; refusing to relabel the same listener' >&2
    return 1
  fi
  kill -0 "$PROXY_LISTENER_PID" 2>/dev/null || { echo 'proxy listener PID is not live' >&2; return 1; }
  listener_command="$(ps -p "$PROXY_LISTENER_PID" -o command=)" || return 1
  [[ "$listener_command" =~ (^|[[:space:]/])kubevpn[[:space:]]+proxy-out([[:space:]]|$) ]] || {
    echo 'proxy listener arguments do not prove kubevpn proxy-out' >&2
    return 1
  }
  [[ ! "$listener_command" =~ [[:space:]]--egress= ]] || {
    echo 'use the exact --egress argument so listener mode is unambiguous' >&2
    return 1
  }
  if [[ "$expected_mode" == host-egress ]]; then
    [[ " $listener_command " =~ [[:space:]]--egress([[:space:]]|$) ]] || {
      echo 'host-egress listener arguments lack --egress' >&2
      return 1
    }
  else
    [[ ! " $listener_command " =~ [[:space:]]--egress([[:space:]]|$) ]] || {
      echo 'cluster-connector listener unexpectedly has --egress' >&2
      return 1
    }
  fi
  PERF_CONFIRMED_PROXY_LABEL="$2"
  PERF_CONFIRMED_PROXY_MODE="$expected_mode"
  PERF_CONFIRMED_PROXY_COMMAND="$listener_command"
  PERF_LAST_PROXY_LISTENER_PID="$PROXY_LISTENER_PID"
}

measure_proxy_cluster_connector() {
  confirm_proxy_listener cluster-connector proxy-cluster-connector || return 1
  OBSERVED_TLS_STATE="${PROXY_CLUSTER_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${PROXY_CLUSTER_OBFUSCATION:-}"
  refresh_path_metadata proxy-cluster-connector "$SERVICE_URL" "$PROXY_URL" || return 1
  record_scenario_provenance proxy-cluster-connector || return 1
  SCENARIO=proxy-out TRANSPORT=cluster-connector RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  PROXY_URL="$PROXY_URL" TARGET_URL="$SERVICE_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-cluster-connector-1.jsonl \
    hack/perf/real-matrix.sh || return 1
  validate_proxy_provenance proxy-cluster-connector cluster-connector "$PROXY_LISTENER_PID"
}

if [[ -z "${SERVICE_URL:-}" ]]; then
  echo 'proxy-cluster-connector: NOT VERIFIED (Service target unavailable)'
elif [[ -z "${PROXY_URL:-}" || -z "${PROXY_LISTENER_PID:-}" ]]; then
  echo 'proxy-cluster-connector: NOT VERIFIED (cluster listener unavailable)'
elif ! measure_proxy_cluster_connector; then
  echo 'proxy-cluster-connector: NOT VERIFIED (confirmation, provenance, or measurement failed)'
fi

measure_proxy_host_egress() {
  confirm_proxy_listener host-egress proxy-host-egress || return 1
  OBSERVED_TLS_STATE="${PROXY_HOST_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${PROXY_HOST_OBFUSCATION:-}"
  refresh_path_metadata proxy-host-egress "$SERVICE_URL" "$PROXY_URL" || return 1
  record_scenario_provenance proxy-host-egress || return 1
  SCENARIO=proxy-out TRANSPORT=host-egress RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  PROXY_URL="$PROXY_URL" TARGET_URL="$SERVICE_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-host-egress-1.jsonl \
    hack/perf/real-matrix.sh || return 1
  validate_proxy_provenance proxy-host-egress host-egress "$PROXY_LISTENER_PID"
}

printf 'OPERATOR CHECKPOINT: activate host-egress with a different listener PID; enter the new PROXY_URL: '
read -r PROXY_URL || PROXY_URL=''
printf 'OPERATOR CHECKPOINT: enter the new live host-egress PROXY_LISTENER_PID: '
read -r PROXY_LISTENER_PID || PROXY_LISTENER_PID=''
if [[ -z "${SERVICE_URL:-}" ]]; then
  echo 'proxy-host-egress: NOT VERIFIED (Service target unavailable)'
elif [[ -z "$PROXY_URL" || -z "$PROXY_LISTENER_PID" ]]; then
  echo 'proxy-host-egress: NOT VERIFIED (host-egress listener unavailable)'
elif ! measure_proxy_host_egress; then
  echo 'proxy-host-egress: NOT VERIFIED (checkpoint, provenance, or measurement failed)'
fi
```

Expected: each confirmed available mode produces five successful runs, followed by exact external-log validation. An unavailable or rejected listener leaves only that mode `NOT VERIFIED`; no result is accepted from a reused PID or arguments inconsistent with its mode.

- [ ] **Step 5: Measure an already active SSH outer transport**

The operator must establish and inspect the SSH data path before this step and set `PERF_SSH_PATH_READY=yes`; no reconnect command belongs to the measurement runbook. Refresh rather than reusing port-forward metadata. SSH has no dependency on Pod, client B, or proxy-out availability, but it does require the Service target.

```bash
measure_service_ssh() {
  OBSERVED_TLS_STATE="${SERVICE_SSH_TLS:-}"
  OBSERVED_OBFUSCATION_STATE="${SERVICE_SSH_OBFUSCATION:-}"
  refresh_path_metadata service-ssh "$SERVICE_URL" || return 1
  record_scenario_provenance service-ssh || return 1
  SCENARIO=cluster TRANSPORT=ssh RUNS=5 FLOWS=1 \
  EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
  PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
  TARGET_URL="$SERVICE_URL" \
  OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-ssh-1.jsonl \
    hack/perf/real-matrix.sh
}
if [[ -z "${SERVICE_URL:-}" ]]; then
  echo 'ssh: NOT VERIFIED (Service target unavailable)'
elif [[ "${PERF_SSH_PATH_READY:-}" != yes ]]; then
  echo 'ssh: NOT VERIFIED (SSH data path unavailable)'
elif ! measure_service_ssh; then
  echo 'ssh: NOT VERIFIED (SSH measurement failed)'
fi
```

Expected: five successful runs only when the operator confirms a reachable, already active SSH data path. Port-forward output is never relabeled as SSH; a missing SSH path does not affect earlier or later evidence validation.

- [ ] **Step 6: Validate and commit only successfully generated real results**

Set `PERF_EVIDENCE_BATCH` to a newline-delimited list of only the current batch's paths. Do not populate it from a glob: previously committed files may be included for schema validation, but only files byte-identical to their tracked `HEAD` blob are exempt from current-revision checks. Every new, deleted/recreated, or modified tracked file must match current `HEAD` in both checkout and operator-attested build revision. Before any new/modified proxy result is staged or committed, its external `PERF_PROVENANCE_LOG` record must contain the exact scenario/mode, live-observation marker, listener PID/arguments, operator confirmation, and matching attested identity; two proxy results in one batch must not share a listener PID. An empty batch skips validation and commits even if unrelated content is staged; a nonempty batch rejects unrelated staged paths.

```bash
batch_paths=()
while IFS= read -r path; do
  [[ -z "$path" ]] || batch_paths+=("$path")
done <<< "${PERF_EVIDENCE_BATCH:-}"
if ((${#batch_paths[@]} == 0)); then
  echo 'no current real-evidence batch; skip validation and commit'
else
python3 - "${batch_paths[@]}" <<'PY'
import json
import math
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys

expected_by_name = {
    '2026-12-12-real-cluster-port-forward-1.jsonl': ('cluster', 'port-forward', 1, 'service-port-forward'),
    '2026-12-12-real-cluster-port-forward-8.jsonl': ('cluster', 'port-forward', 8, 'service-port-forward'),
    '2026-12-12-real-cluster-pod-port-forward-1.jsonl': ('cluster', 'port-forward', 1, 'pod-port-forward'),
    '2026-12-12-real-crossclient-port-forward-1.jsonl': ('crossclient', 'port-forward', 1, 'client-b-port-forward'),
    '2026-12-12-real-proxy-out-cluster-connector-1.jsonl': ('proxy-out', 'cluster-connector', 1, 'proxy-cluster-connector'),
    '2026-12-12-real-proxy-out-host-egress-1.jsonl': ('proxy-out', 'host-egress', 1, 'proxy-host-egress'),
    '2026-12-12-real-cluster-ssh-1.jsonl': ('cluster', 'ssh', 1, 'service-ssh'),
}
sanitized_command = (
    'curl --disable --fail --silent --output /dev/null --write-out '
    '"%{time_total} %{size_download}\\n" --max-time 600 '
    '[direct: --proxy "" --noproxy "*"; explicit: --noproxy "" --proxy PROXY_URL] '
    'TARGET_URL; URL values omitted'
)

def require(condition, message):
    if not condition:
        raise ValueError(message)

def reject_json_constant(value):
    raise ValueError(f'non-standard JSON constant: {value}')

def finite_number(value):
    return (
        isinstance(value, (int, float)) and not isinstance(value, bool)
        and math.isfinite(value)
    )

def tracked_in_head(path):
    return subprocess.run(
        ['git', 'cat-file', '-e', f'HEAD:{path.as_posix()}'],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    ).returncode == 0

def byte_identical_to_head(path):
    if not tracked_in_head(path):
        return False
    head_blob = subprocess.check_output(
        ['git', 'rev-parse', f'HEAD:{path.as_posix()}'], text=True,
    ).strip()
    current_blob = subprocess.check_output(
        ['git', 'hash-object', path.as_posix()], text=True,
    ).strip()
    return current_blob == head_blob

def validate_proxy_provenance(path, label, mode, revision):
    log_value = os.environ.get('PERF_PROVENANCE_LOG')
    require(log_value, f'{path}: PERF_PROVENANCE_LOG is required for proxy evidence')
    log_path = Path(log_value)
    require(log_path.is_absolute() and log_path.is_file(), f'{path}: missing external provenance log')
    require(
        os.path.commonpath([str(log_path.resolve()), str(Path.cwd().resolve())])
        != str(Path.cwd().resolve()),
        f'{path}: provenance log must be outside the checkout',
    )
    records = []
    current = {}
    for line in log_path.read_text().splitlines():
        if not line:
            continue
        require('=' in line, f'{path}: malformed provenance line')
        key, value = line.split('=', 1)
        if key == 'end_scenario':
            require(current.get('scenario') == value, f'{path}: mismatched provenance record')
            records.append(current)
            current = {}
        else:
            require(key not in current or key == 'process_pid', f'{path}: duplicate {key}')
            current[key] = value
    require(not current, f'{path}: unterminated provenance record')
    matching = [record for record in records if record.get('scenario') == label]
    require(matching, f'{path}: missing external provenance for {label}')
    record = matching[-1]
    expected = {
        'identity_basis': 'operator-attestation-not-cryptographic-runtime-verification',
        'binary_sha256': r'[0-9a-f]{64}',
        'checkout_revision': revision,
        'binary_revision': revision,
        'operator_confirmation': mode,
        'listener_mode': mode,
        'listener_observed_live': 'true',
    }
    for key, value in expected.items():
        if key == 'binary_sha256':
            require(re.fullmatch(value, record.get(key, '')) is not None, f'{path}: invalid {key}')
        else:
            require(record.get(key) == value, f'{path}: invalid {key}')
    for key in ('build_provenance_log', 'cli_version', 'user_daemon_version', 'root_daemon_version'):
        require(record.get(key), f'{path}: missing {key}')
    require(record['cli_version'] == record['user_daemon_version'] == record['root_daemon_version'], f'{path}: daemon versions differ')
    listener_pid = record.get('listener_pid', '')
    require(re.fullmatch(r'[1-9][0-9]*', listener_pid) is not None, f'{path}: missing listener PID')
    arguments = shlex.split(record.get('listener_command', ''))
    require('proxy-out' in arguments, f'{path}: listener is not proxy-out')
    proxy_index = arguments.index('proxy-out')
    require(
        proxy_index > 0 and os.path.basename(arguments[proxy_index - 1]) == 'kubevpn',
        f'{path}: listener executable is not kubevpn',
    )
    require(
        ('--egress' in arguments) == (mode == 'host-egress'),
        f'{path}: listener arguments do not prove {mode}',
    )
    print(f'{path}: external {mode} listener provenance: PASS (operator attestation)')
    return listener_pid

paths = [Path(value) for value in sys.argv[1:]]
require(paths, 'the current evidence batch must not be empty')
require(len(set(paths)) == len(paths), 'duplicate evidence path in current batch')
revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
proxy_listener_pids = {}
for path in paths:
    require(not path.is_absolute() and '..' not in path.parts, (str(path), 'unsafe path'))
    require(path.parent == Path('docs/superpowers/specs'), (str(path), 'unexpected directory'))
    require(path.is_file(), (str(path), 'missing evidence file'))
    require(path.name in expected_by_name, (str(path), 'missing scenario expectations'))
    requires_current_revision = not byte_identical_to_head(path)
    scenario, transport, flows, path_label = expected_by_name[path.name]
    if scenario == 'proxy-out' and requires_current_revision:
        listener_pid = validate_proxy_provenance(path, path_label, transport, revision)
        for other_path, other_pid in proxy_listener_pids.items():
            require(listener_pid != other_pid, f'{path}: same listener PID as {other_path}')
        proxy_listener_pids[path] = listener_pid
    rows = [
        json.loads(line, parse_constant=reject_json_constant)
        for line in path.read_text().splitlines()
    ]
    require(len(rows) == 5, (str(path), len(rows)))
    require(all(isinstance(row, dict) for row in rows), str(path))
    require([row.get('run') for row in rows] == [1, 2, 3, 4, 5], str(path))
    for row in rows:
        require(row.get('scenario') == scenario, (str(path), row.get('scenario')))
        require(row.get('transport') == transport, (str(path), row.get('transport')))
        require(row.get('path_label') == path_label, (str(path), row.get('path_label')))
        require(isinstance(row.get('revision'), str) and row['revision'], str(path))
        require(isinstance(row.get('kubevpn_revision'), str) and row['kubevpn_revision'], str(path))
        if requires_current_revision:
            require(row['revision'] == revision, (str(path), 'checkout revision'))
            require(row['kubevpn_revision'] == revision, (str(path), 'binary revision'))
        require(row.get('flows') == flows, (str(path), row.get('flows')))
        for field in ('platform', 'machine', 'hardware', 'go_version', 'kubevpn_version'):
            require(isinstance(row.get(field), str) and row[field], (str(path), field))
        for field in ('machine', 'hardware', 'kubevpn_version'):
            require(row[field] not in {'not-applicable', 'unknown'}, (str(path), field))
        require(row.get('cluster_context') and row['cluster_context'] != 'not-applicable', str(path))
        require(finite_number(row.get('rtt_ms')) and row['rtt_ms'] > 0, str(path))
        require(row.get('tls') and row['tls'] != 'not-applicable', str(path))
        require(row.get('obfuscation') and row['obfuscation'] != 'not-applicable', str(path))
        require(row.get('command') == sanitized_command, (str(path), 'sanitized command'))
        require(row.get('expected_payload_bytes') == 67108864, str(path))
        require(row.get('total_bytes') == 67108864 * flows, str(path))
        require(finite_number(row.get('wall_seconds')) and row['wall_seconds'] > 0, str(path))
        request_seconds = row.get('request_seconds')
        require(isinstance(request_seconds, list) and len(request_seconds) == flows, str(path))
        require(all(finite_number(seconds) and seconds > 0 for seconds in request_seconds), str(path))
        require(finite_number(row.get('aggregate_MBps')) and row['aggregate_MBps'] > 0, str(path))
        require(math.isclose(
            row['aggregate_MBps'], row['total_bytes'] / row['wall_seconds'] / 1_000_000,
            rel_tol=1e-12,
        ), str(path))
    print(
        path, 'five sequential validated real samples: PASS',
        'current-revision' if requires_current_revision else 'head-identical-historical',
    )
subprocess.run(['git', 'add', '--', *map(str, paths)], check=True)
allowed = {path.as_posix() for path in paths}
staged = subprocess.check_output(
    ['git', 'diff', '--cached', '--name-only', '-z'], text=True,
).split('\0')
unexpected = sorted(path for path in staged if path and path not in allowed)
require(not unexpected, f'unrelated staged paths refused: {unexpected}')
PY
if git diff --cached --quiet -- "${batch_paths[@]}"; then
  echo 'no changes in the current real-evidence batch'
else
  go build ./...
  go vet ./pkg/...
  go test ./pkg/...
  make ut-compile
  git commit --only -m "docs: record real transport performance matrix" -- "${batch_paths[@]}"
fi
fi
```

Expected: only complete five-run files in the explicit current batch with sequential run numbers, scenario-specific path labels, 64 MiB per-flow payloads, finite numeric metadata, exact sanitized commands, and elapsed-wall-time aggregate throughput are committed. New, deleted/recreated, and modified tracked files must match current `HEAD` in both checkout and operator-attested build revisions; only tracked files byte-identical to their `HEAD` blob receive the historical stale-revision exemption, with the same schema/scenario checks in both cases. New/modified proxy results additionally require validated external listener records and distinct PIDs within the batch. Empty batches skip commits based only on the batch list, unrelated staged paths reject nonempty batches, and unknown filenames are rejected. Unavailable scenarios remain not verified instead of creating empty evidence. Runtime daemon revisions remain operator attestations, not cryptographic identities.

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
python3 hack/perf/real_matrix_regression.py
bash -n hack/perf/real-matrix.sh
go test ./pkg/localproxy -run '^$' \
  -bench 'BenchmarkProxyOut(Throughput|Connect)$' \
  -benchtime=10x -count=1
```

Expected: all commands exit 0, with the same benchmark sub-test counts as Task 1.

- [ ] **Step 3: Check documentation and working-tree scope**

```bash
git diff --check f8ec08787 || exit 1
if ! python3 - <<'PY'
import subprocess
import sys

measurement_paths = {
    'docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md',
    'docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt',
    'docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt',
    'docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt',
    'docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt',
    'hack/perf/real-matrix.sh',
    'hack/perf/real_matrix_regression.py',
    'pkg/localproxy/relay_bench_test.go',
}
real_result_paths = {
    'docs/superpowers/specs/2026-12-12-real-cluster-port-forward-1.jsonl',
    'docs/superpowers/specs/2026-12-12-real-cluster-port-forward-8.jsonl',
    'docs/superpowers/specs/2026-12-12-real-cluster-pod-port-forward-1.jsonl',
    'docs/superpowers/specs/2026-12-12-real-crossclient-port-forward-1.jsonl',
    'docs/superpowers/specs/2026-12-12-real-proxy-out-cluster-connector-1.jsonl',
    'docs/superpowers/specs/2026-12-12-real-proxy-out-host-egress-1.jsonl',
    'docs/superpowers/specs/2026-12-12-real-cluster-ssh-1.jsonl',
}
authorized_cancellation_paths = {
    'pkg/localproxy/socks5.go',
    'pkg/localproxy/httpconnect.go',
    'docs/21-local-proxy.md',
}
allowed = measurement_paths | real_result_paths | authorized_cancellation_paths
changed = {path for path in subprocess.check_output(
    ['git', 'diff', '--name-only', 'f8ec08787'], text=True,
).splitlines() if path}
untracked = {path for path in subprocess.check_output(
    ['git', 'ls-files', '--others', '--exclude-standard'], text=True,
).splitlines() if path}
ignored_untracked = {path for path in subprocess.check_output(
    ['git', 'ls-files', '--others', '--ignored', '--exclude-standard'], text=True,
).splitlines() if path}
unexpected = sorted((changed | untracked | ignored_untracked) - allowed)
if unexpected:
    print(f'unauthorized paths in measurement branch: {unexpected}', file=sys.stderr)
    raise SystemExit(1)
PY
then
  echo 'measurement scope validation failed' >&2
  exit 1
fi
git status --short
git diff --name-only f8ec08787
```

Expected: no whitespace errors; only this implementation plan, benchmark, runner, performance evidence, the seven planned real JSONL paths, and the separately authorized `pkg/localproxy/socks5.go`, `pkg/localproxy/httpconnect.go`, and `docs/21-local-proxy.md` cancellation changes appear. Every other tracked, ordinary untracked, or ignored untracked production source, `cmd/`, tunnel, generated protobuf, and generated Syncthing asset change is rejected; the ignored query is exactly `git ls-files --others --ignored --exclude-standard`. The shell exits nonzero on validation failure even when the caller did not enable `errexit`.

- [ ] **Step 4: Deliver the evidence decision**

Use this exact decision rule:

- If no production function passes every Task 4 admission condition, report `measurement foundation complete; no production hot spot admitted` and stop. Do not claim improved throughput.
- If exactly one production function passes every condition, report its file, line, profile percentage, affected baseline, and proposed single-change hypothesis, then request approval for a separate implementation plan. Do not implement it in this plan.
- If multiple functions pass, select only the one with the largest directly attributable production CPU percentage; when allocation is the primary signal, select the largest directly attributable `alloc_space` percentage instead. Keep every other candidate out of the next plan.

- [ ] **Step 5: Commit any remaining verification evidence**

```bash
verification_paths=(
  docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline.txt
  docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt
  docs/superpowers/specs/2026-12-12-tunnel-performance-baseline-5.txt
  docs/superpowers/specs/2026-12-12-localproxy-performance-profile.txt
  hack/perf/real-matrix.sh
  hack/perf/real_matrix_regression.py
  pkg/localproxy/relay_bench_test.go
)
git add -- "${verification_paths[@]}"
git diff --cached --check
python3 - "${verification_paths[@]}" <<'PY'
from pathlib import Path
import subprocess
import sys
allowed = {Path(value).as_posix() for value in sys.argv[1:]}
staged = subprocess.check_output(
    ['git', 'diff', '--cached', '--name-only', '-z'], text=True,
).split('\0')
unexpected = sorted(path for path in staged if path and path not in allowed)
if unexpected:
    raise ValueError(f'unrelated staged paths refused: {unexpected}')
PY
if git diff --cached --quiet -- "${verification_paths[@]}"; then
  echo 'no remaining measurement evidence to commit'
else
  go build ./...
  go vet ./pkg/...
  go test ./pkg/...
  make ut-compile
  git commit --only -m "docs: complete transport performance measurement foundation" -- "${verification_paths[@]}"
fi
```

Expected: the explicit list contains only this plan, measurement tooling, fixture, and frozen evidence. Any unrelated staged path aborts before the full verification loop or commit; an empty diff within the listed paths skips the commit.

## Final Reporting Contract

The final response must distinguish:

1. **Measured foundation completed:** benchmark and runner behavior verified by commands.
2. **Real environments verified:** list only scenarios with complete raw JSONL files.
3. **Not verified:** name missing SSH, second-client, cluster, or other environments explicitly.
4. **Production performance changed:** `no` for this plan.
5. **Next action:** either `no production hot spot admitted` or one exact hot spot with profile evidence and a separate plan request.

Never translate localproxy loopback `MB/s`, synthetic TLS-versus-raw results, or a single best run into a claim of overall KubeVPN improvement.
