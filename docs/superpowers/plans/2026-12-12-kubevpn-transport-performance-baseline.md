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
- Create `hack/perf/real_matrix_regression.py`: executable local-only runner, evidence-batch, UID-cleanup, and listener-lifecycle regressions.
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
- Every real runner invocation sets `EXPECTED_PAYLOAD_BYTES=67108864`, `CLUSTER_CONTEXT="$KUBE_CONTEXT"`, freshly measured `RTT_MS="$PERF_RTT_MS"`, exact `PATH_LABEL="$PERF_PATH_LABEL"`, and freshly observed non-secret `TLS="$PERF_TLS_STATE"` / `OBFUSCATION="$PERF_OBFUSCATION_STATE"` values. All invocations inherit measured machine/hardware identity and the exact KubeVPN binary version/full revision verified against the clean intended checkout.
- Produces: raw JSONL measurements for every available scenario; unavailable scenarios are explicitly reported as not verified.

Run Steps 1–7 in the same Bash shell. Step 1 enables `set -euo pipefail` and installs an `EXIT` trap whose ownership flags must remain live through every scenario and any mid-scenario failure.

- [ ] **Step 1: Deploy the fixed-size cluster target in the test namespace**

Use the documented remote context, never the unreachable default `orbstack` context. Generate a fresh `PERF_RUN_ID` and place it in the Deployment metadata/Pod template, Service metadata, and Service selector. Check both names before creating either resource. `--ignore-not-found` makes an absent resource return empty output while an API failure still aborts the shell. Record ownership immediately after each successful create/expose. If create/expose fails or returns no UID, re-fetch by name and adopt only a resource whose `kubevpn.dev/perf-run-id` label exactly matches this run; an absent, unreadable, or unrelated resource stays unowned and is never deleted. This handles a committed create whose response was lost without name-only ambiguity. The trap never deletes a resource whose flag is zero:

The installed kubectl has no direct UID-precondition delete option. Use the repository's installed client-go `metav1.DeleteOptions` API instead; never fall back to name-only deletion. The helper applies a 15-second REST request timeout, a 30-second delete context, and a 90-second deletion wait. The same `EXIT` path owns the optional standalone proxy PID and both created resource UIDs.

```bash
set -euo pipefail
export KUBECONFIG=/data/.kube/config
export KUBE_CONTEXT=kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027
export PERF_NAMESPACE=default
PERF_RUN_ID="$(python3 - <<'PY'
import secrets
print(secrets.token_hex(16))
PY
)"
export PERF_RUN_ID
created_deployment=0
created_service=0
created_deployment_uid=''
created_service_uid=''
proxy_pid=''
perf_helper_dir="$(mktemp -d)"
cat >"$perf_helper_dir/delete.go" <<'GO'
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
)

func deleteByUID() error {
	if len(os.Args) != 5 {
		return fmt.Errorf("usage: delete kind namespace name uid")
	}
	kind, namespace, name, uid := os.Args[1], os.Args[2], os.Args[3], types.UID(os.Args[4])
	raw, err := clientcmd.LoadFromFile(os.Getenv("KUBECONFIG"))
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(
		*raw, os.Getenv("KUBE_CONTEXT"), &clientcmd.ConfigOverrides{}, nil,
	).ClientConfig()
	if err != nil {
		return fmt.Errorf("select cluster context: %w", err)
	}
	config.Timeout = 15 * time.Second
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create kubernetes client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: ptr.To(uid)}}
	switch kind {
	case "service":
		err = client.CoreV1().Services(namespace).Delete(ctx, name, opts)
	case "deployment":
		err = client.AppsV1().Deployments(namespace).Delete(ctx, name, opts)
	default:
		return fmt.Errorf("unsupported resource kind %q", kind)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s with UID precondition: %w", kind, err)
	}
	return wait.PollUntilContextTimeout(
		context.Background(), time.Second, 90*time.Second, true,
		func(ctx context.Context) (bool, error) {
			switch kind {
			case "service":
				_, err = client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
			case "deployment":
				_, err = client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
			}
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				return false, fmt.Errorf("wait for %s deletion: %w", kind, err)
			}
			return false, nil
		},
	)
}

func main() {
	if err := deleteByUID(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
GO

stop_proxy_listener() {
  local pid="$proxy_pid"
  local status=0
  proxy_pid=''
  [[ -n "$pid" ]] || return 0
  if kill -0 "$pid" 2>/dev/null; then
    kill "$pid" 2>/dev/null || status=$?
    for _ in {1..50}; do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || status=$?
    fi
  fi
  wait "$pid" 2>/dev/null || true
  return "$status"
}

start_proxy_listener() {
  local mode="$1"
  if ! python3 - <<'PY'
import socket
sock = socket.socket()
try:
    sock.bind(('127.0.0.1', 1081))
finally:
    sock.close()
PY
  then
    echo 'refusing to start proxy-out: 127.0.0.1:1081 is already occupied' >&2
    return 2
  fi
  local args=(proxy-out --listen-socks 127.0.0.1:1081 --context "$KUBE_CONTEXT")
  if [[ "$mode" == host-egress ]]; then
    args+=(--egress)
  elif [[ "$mode" != cluster ]]; then
    echo "unknown proxy-out mode: $mode" >&2
    return 2
  fi
  ./bin/kubevpn "${args[@]}" >"$perf_helper_dir/proxy-$mode.log" 2>&1 &
  proxy_pid=$!
  if ! python3 - "$proxy_pid" <<'PY'
import os
import socket
import sys
import time
pid = int(sys.argv[1])
deadline = time.monotonic() + float(os.environ.get('PERF_PROXY_READY_SECONDS', '15'))
while time.monotonic() < deadline:
    try:
        os.kill(pid, 0)
        with socket.create_connection(('127.0.0.1', 1081), timeout=0.1):
            raise SystemExit(0)
    except (OSError, ProcessLookupError):
        time.sleep(0.05)
raise SystemExit('owned proxy-out listener did not become ready before the deadline')
PY
  then
    stop_proxy_listener || true
    return 1
  fi
}

recover_created_resource() {
  local kind="$1"
  local document
  local uid
  if ! document="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
    --request-timeout=15s get "$kind" kubevpn-perf-target -o json 2>/dev/null)"; then
    return 1
  fi
  uid="$(python3 - "$PERF_RUN_ID" "$document" <<'PY'
import json
import sys

document = json.loads(sys.argv[2])
metadata = document.get('metadata', {})
labels = metadata.get('labels', {})
uid = metadata.get('uid', '')
if labels.get('kubevpn.dev/perf-run-id') == sys.argv[1] and isinstance(uid, str):
    print(uid)
PY
)" || return 1
  [[ -n "$uid" ]] || return 1
  case "$kind" in
    deployment)
      created_deployment_uid="$uid"
      created_deployment=1
      ;;
    service)
      created_service_uid="$uid"
      created_service=1
      ;;
    *)
      return 1
      ;;
  esac
}

create_perf_deployment() {
  local status
  local uid
  set +e
  uid="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
    --request-timeout=15s create -f - -o jsonpath='{.metadata.uid}' <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kubevpn-perf-target
  labels:
    app: kubevpn-perf-target
    kubevpn.dev/perf-run-id: "$PERF_RUN_ID"
spec:
  replicas: 1
  selector:
    matchLabels:
      kubevpn.dev/perf-run-id: "$PERF_RUN_ID"
  template:
    metadata:
      labels:
        app: kubevpn-perf-target
        kubevpn.dev/perf-run-id: "$PERF_RUN_ID"
    spec:
      containers:
        - name: nginx
          image: nginx:1.27-alpine
          ports:
            - containerPort: 80
EOF
)"
  status=$?
  set -e
  if ((status == 0)) && [[ -n "$uid" ]]; then
    created_deployment_uid="$uid"
    created_deployment=1
    return 0
  fi
  if recover_created_resource deployment; then
    printf 'recovered committed deployment for run %s after create response was lost\n' "$PERF_RUN_ID" >&2
    return 0
  fi
  echo 'deployment create failed without a recoverable resource owned by this run' >&2
  ((status != 0)) || status=1
  return "$status"
}

create_perf_service() {
  local status
  local uid
  set +e
  uid="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
    --request-timeout=15s expose deployment kubevpn-perf-target \
    --port=80 --target-port=80 \
    --labels="kubevpn.dev/perf-run-id=$PERF_RUN_ID" \
    --selector="kubevpn.dev/perf-run-id=$PERF_RUN_ID" \
    -o jsonpath='{.metadata.uid}')"
  status=$?
  set -e
  if ((status == 0)) && [[ -n "$uid" ]]; then
    created_service_uid="$uid"
    created_service=1
    return 0
  fi
  if recover_created_resource service; then
    printf 'recovered committed Service for run %s after expose response was lost\n' "$PERF_RUN_ID" >&2
    return 0
  fi
  echo 'Service expose failed without a recoverable resource owned by this run' >&2
  ((status != 0)) || status=1
  return "$status"
}

cleanup_perf_target() {
  local status=$?
  local cleanup_status=0
  stop_proxy_listener || cleanup_status=$?
  if ((created_service)); then
    go run "$perf_helper_dir/delete.go" service "$PERF_NAMESPACE" \
      kubevpn-perf-target "$created_service_uid" || cleanup_status=$?
    created_service=0
  fi
  if ((created_deployment)); then
    go run "$perf_helper_dir/delete.go" deployment "$PERF_NAMESPACE" \
      kubevpn-perf-target "$created_deployment_uid" || cleanup_status=$?
    created_deployment=0
  fi
  rm -rf "$perf_helper_dir"
  if ((status == 0)); then
    status=$cleanup_status
  fi
  return "$status"
}
trap cleanup_perf_target EXIT

existing_deployment="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  --request-timeout=15s get deployment kubevpn-perf-target --ignore-not-found -o name)"
existing_service="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  --request-timeout=15s get service kubevpn-perf-target --ignore-not-found -o name)"
if [[ -n "$existing_deployment" || -n "$existing_service" ]]; then
  printf 'pre-existing performance target resources; refusing to create or delete them\n' >&2
  exit 2
fi

create_perf_deployment
kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  --request-timeout=15s rollout status deployment/kubevpn-perf-target --timeout=120s
kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  --request-timeout=15s exec deployment/kubevpn-perf-target -- \
  dd if=/dev/urandom of=/usr/share/nginx/html/payload bs=1m count=64
create_perf_service
```

Expected: deployment becomes available, the payload has exactly 64 MiB, and Service `kubevpn-perf-target` exists. If either identically named resource already exists, Step 1 exits 2 before creation and the trap deletes nothing. A create/expose timeout re-fetches and adopts only the exact run-ID resource before continuing, so normal and later-failure cleanup delete its recovered UID. An ambiguous unrelated same-name resource is never adopted or deleted. A later rollout, payload, expose, scenario, validation, or commit failure attempts both created-resource cleanups with server-side UID preconditions and bounded API/delete waits while preserving the original status. The same trap kills/waits only the owned proxy PID on success or failure.

- [ ] **Step 2: Build the measured binary and measure macOS to Service through port-forward transport**

Build and run one exact binary for the CLI, daemon, and every standalone listener. Require a completely clean checkout, including untracked files, before building. Stop the previous daemon before reconnecting with `./bin/kubevpn`; ignore a failed quit only when its output explicitly confirms `daemon not running`, and stop the run on every other quit failure. Poll both daemon Unix-socket endpoints until neither accepts connections before building or starting the measured binary, so a same-version daemon from a different revision cannot survive into measurement. `make kubevpn` receives the full checkout SHA rather than its default abbreviated SHA. After reconnecting, the version check also rejects an `unknown` or mismatched daemon version. Record machine model and CPU hardware separately from `uname` OS/architecture.

`refresh_path_metadata` measures HTTP start-transfer round-trip latency through the selected direct or explicit-proxy transport. After every path or outer-transport change, inspect the newly active connection/listener and assign fresh non-secret `OBSERVED_TLS_STATE` and `OBSERVED_OBFUSCATION_STATE` values before calling it. The function clears prior results and unsets those observed inputs after each call, so a later path cannot silently reuse them.

```bash
SERVICE_URL=http://kubevpn-perf-target.default.svc.cluster.local/payload
PERF_CHECKOUT_REVISION="$(git rev-parse HEAD)"
if [[ -n "$(git status --porcelain)" ]]; then
  echo 'real evidence requires a completely clean checkout, including no untracked files' >&2
  exit 2
fi
set +e
PERF_QUIT_OUTPUT="$(./bin/kubevpn quit 2>&1)"
PERF_QUIT_STATUS=$?
set -e
if ((PERF_QUIT_STATUS != 0)); then
  if ! python3 - "$PERF_QUIT_OUTPUT" <<'PY'
import sys

value = sys.argv[1].strip().lower()
confirmed_not_running = {
    'daemon not running',
    'daemon-not-running',
    'error: daemon not running',
}
raise SystemExit(0 if value in confirmed_not_running else 1)
PY
  then
    printf 'kubevpn quit failed without a confirmed daemon-not-running result: %s\n' \
      "$PERF_QUIT_OUTPUT" >&2
    exit "$PERF_QUIT_STATUS"
  fi
fi
PERF_DAEMON_STOP_SECONDS="${PERF_DAEMON_STOP_SECONDS:-30}"
python3 - "$PERF_DAEMON_STOP_SECONDS" <<'PY'
import os
from pathlib import Path
import socket
import sys
import time

daemon_dir = Path(os.environ['HOME']) / '.kubevpn/daemon'
endpoints = [daemon_dir / 'user_daemon.sock', daemon_dir / 'root_daemon.sock']
def endpoint_available(path):
    if not path.exists():
        return False
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(0.1)
        try:
            sock.connect(str(path))
        except OSError:
            return False
        return True

deadline = time.monotonic() + float(sys.argv[1])
while any(endpoint_available(path) for path in endpoints):
    if time.monotonic() >= deadline:
        raise SystemExit('previous daemon endpoint is still available after quit')
    time.sleep(0.05)
PY
GIT_COMMIT="$PERF_CHECKOUT_REVISION" make kubevpn
# Establish the normal connection with ./bin/kubevpn and the remote context before continuing.
PERF_VERSION_OUTPUT="$(./bin/kubevpn version)"
PERF_KUBEVPN_VERSION="$(awk -F': ' '/^    Version:/ {print $2}' <<<"$PERF_VERSION_OUTPUT")"
PERF_DAEMON_VERSION="$(awk -F': ' '/^    Daemon:/ {print $2}' <<<"$PERF_VERSION_OUTPUT")"
PERF_KUBEVPN_REVISION="$(awk -F': ' '/^    Git commit:/ {print $2}' <<<"$PERF_VERSION_OUTPUT")"
[[ "$PERF_KUBEVPN_REVISION" == "$PERF_CHECKOUT_REVISION" ]]
[[ -n "$PERF_KUBEVPN_VERSION" && "$PERF_KUBEVPN_VERSION" != unknown ]]
[[ "$PERF_DAEMON_VERSION" == "$PERF_KUBEVPN_VERSION" ]]
PERF_MACHINE="$(sysctl -n hw.model)"
PERF_HARDWARE="$(sysctl -n machdep.cpu.brand_string)"
export MACHINE="$PERF_MACHINE" HARDWARE="$PERF_HARDWARE"
export KUBEVPN_VERSION="$PERF_KUBEVPN_VERSION" KUBEVPN_REVISION="$PERF_KUBEVPN_REVISION"
unset http_proxy https_proxy all_proxy no_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY

refresh_path_metadata() {
  local label="$1"
  local url="$2"
  local proxy="${3:-}"
  PERF_PATH_LABEL=''
  PERF_RTT_MS=''
  PERF_TLS_STATE=''
  PERF_OBFUSCATION_STATE=''
  : "${OBSERVED_TLS_STATE:?reinspect the newly active path and set its TLS state}"
  : "${OBSERVED_OBFUSCATION_STATE:?reinspect the newly active path and set its obfuscation state}"
  [[ "$OBSERVED_TLS_STATE" != not-applicable ]]
  [[ "$OBSERVED_OBFUSCATION_STATE" != not-applicable ]]
  local curl_args=(curl --disable --fail --silent --head --output /dev/null \
    --write-out '%{time_starttransfer}' --max-time 30)
  if [[ -n "$proxy" ]]; then
    curl_args+=(--noproxy '' --proxy "$proxy")
  else
    curl_args+=(--proxy '' --noproxy '*')
  fi
  local rtt_seconds
  rtt_seconds="$("${curl_args[@]}" "$url")"
  PERF_RTT_MS="$(python3 - "$rtt_seconds" <<'PY'
import math
import sys
value = float(sys.argv[1]) * 1000
if not math.isfinite(value) or value <= 0:
    raise SystemExit('measured path RTT must be finite and positive')
print(f'{value:.6f}')
PY
)"
  PERF_PATH_LABEL="$label"
  PERF_TLS_STATE="$OBSERVED_TLS_STATE"
  PERF_OBFUSCATION_STATE="$OBSERVED_OBFUSCATION_STATE"
  unset OBSERVED_TLS_STATE OBSERVED_OBFUSCATION_STATE
  printf 'path=%s rtt_ms=%s tls=%s obfuscation=%s\n' \
    "$PERF_PATH_LABEL" "$PERF_RTT_MS" "$PERF_TLS_STATE" "$PERF_OBFUSCATION_STATE"
}

# Inspect the new Service/port-forward connection before assigning these values.
OBSERVED_TLS_STATE="$SERVICE_PORT_FORWARD_TLS"
OBSERVED_OBFUSCATION_STATE="$SERVICE_PORT_FORWARD_OBFUSCATION"
refresh_path_metadata service-port-forward "$SERVICE_URL"
```

Each invocation inherits the measured machine, hardware, and binary identity exported above and records the freshly bound `PATH_LABEL`:

```bash
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$SERVICE_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=8 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$SERVICE_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-port-forward-8.jsonl \
  hack/perf/real-matrix.sh
```

Expected: each new JSONL contains five successful runs. A failed DNS, connection, timeout, or HTTP result is an environment failure to diagnose, not a passing performance sample. Both flow counts share one refresh because the path and outer transport do not change between them.

- [ ] **Step 3: Measure macOS to Pod IP and client-to-client paths**

Get the target Pod IP, inspect the active path again, and refresh metadata before the direct Pod URL run:

```bash
POD_IP="$(kubectl --context "$KUBE_CONTEXT" -n "$PERF_NAMESPACE" \
  --request-timeout=15s get pod -l "kubevpn.dev/perf-run-id=$PERF_RUN_ID" -o jsonpath='{.items[0].status.podIP}')"
POD_URL="http://$POD_IP/payload"
OBSERVED_TLS_STATE="$POD_PORT_FORWARD_TLS"
OBSERVED_OBFUSCATION_STATE="$POD_PORT_FORWARD_OBFUSCATION"
refresh_path_metadata pod-port-forward "$POD_URL"
SCENARIO=cluster TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$POD_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-pod-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
```

For client-to-client, start the same fixed-size HTTP payload on client B and set `CLIENT_B_PAYLOAD_URL` to client B's KubeVPN TUN IP and actual HTTP port. Inspect the newly selected client-to-client path, assign fresh observed values, and refresh again:

```bash
OBSERVED_TLS_STATE="$CLIENT_B_PORT_FORWARD_TLS"
OBSERVED_OBFUSCATION_STATE="$CLIENT_B_PORT_FORWARD_OBFUSCATION"
refresh_path_metadata client-b-port-forward "$CLIENT_B_PAYLOAD_URL"
SCENARIO=crossclient TRANSPORT=port-forward RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$CLIENT_B_PAYLOAD_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-crossclient-port-forward-1.jsonl \
  hack/perf/real-matrix.sh
```

Expected: five successful runs when client B is available. If no second client is available, record `crossclient: NOT VERIFIED (second client unavailable)`; do not substitute the cluster result.

- [ ] **Step 4: Measure both proxy-out connector modes**

Use only the owned listener helpers from Step 1. Each helper refuses a pre-occupied port, records exactly one background PID, performs bounded readiness, and is stopped through the same function used by the `EXIT` trap. Refresh metadata after every connector-mode change:

```bash
PROXY_URL=socks5h://127.0.0.1:1081
start_proxy_listener cluster
OBSERVED_TLS_STATE="$PROXY_CLUSTER_TLS"
OBSERVED_OBFUSCATION_STATE="$PROXY_CLUSTER_OBFUSCATION"
refresh_path_metadata proxy-cluster-connector "$SERVICE_URL" "$PROXY_URL"
SCENARIO=proxy-out TRANSPORT=cluster-connector RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
PROXY_URL="$PROXY_URL" TARGET_URL="$SERVICE_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-cluster-connector-1.jsonl \
  hack/perf/real-matrix.sh
stop_proxy_listener

start_proxy_listener host-egress
OBSERVED_TLS_STATE="$PROXY_HOST_TLS"
OBSERVED_OBFUSCATION_STATE="$PROXY_HOST_OBFUSCATION"
refresh_path_metadata proxy-host-egress "$SERVICE_URL" "$PROXY_URL"
SCENARIO=proxy-out TRANSPORT=host-egress RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
PROXY_URL="$PROXY_URL" TARGET_URL="$SERVICE_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-proxy-out-host-egress-1.jsonl \
  hack/perf/real-matrix.sh
stop_proxy_listener
```

Expected: each mode produces five successful runs and is compared only with its own baseline. Any failure triggers the same PID cleanup as normal completion; no prose-only stop step is required.

- [ ] **Step 5: Measure the SSH outer transport**

Reconnect with `./bin/kubevpn` using the user's existing SSH jump configuration, verify the active data path is SSH, inspect its newly active TLS/obfuscation settings, and refresh rather than reusing the port-forward metadata:

```bash
OBSERVED_TLS_STATE="$SERVICE_SSH_TLS"
OBSERVED_OBFUSCATION_STATE="$SERVICE_SSH_OBFUSCATION"
refresh_path_metadata service-ssh "$SERVICE_URL"
SCENARIO=cluster TRANSPORT=ssh RUNS=5 FLOWS=1 \
EXPECTED_PAYLOAD_BYTES=67108864 CLUSTER_CONTEXT="$KUBE_CONTEXT" RTT_MS="$PERF_RTT_MS" \
PATH_LABEL="$PERF_PATH_LABEL" TLS="$PERF_TLS_STATE" OBFUSCATION="$PERF_OBFUSCATION_STATE" \
TARGET_URL="$SERVICE_URL" \
OUTPUT=docs/superpowers/specs/2026-12-12-real-cluster-ssh-1.jsonl \
  hack/perf/real-matrix.sh
```

Expected: five successful runs only when SSH credentials and a reachable SSH data path are available. Otherwise record `ssh: NOT VERIFIED (SSH data path unavailable)` and do not compare port-forward output as though it were SSH.

- [ ] **Step 6: Validate and commit only successfully generated real results**

Set `PERF_EVIDENCE_BATCH` to a newline-delimited list of only the current batch's paths. Do not populate it from a glob: previously committed files may be included for schema validation, but only files byte-identical to their tracked `HEAD` blob are exempt from current-revision checks. Every new, deleted/recreated, or modified tracked file must match current `HEAD` in both checkout and measured-binary revisions. An empty batch skips validation and commits even if unrelated content is staged; a nonempty batch rejects unrelated staged paths.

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
from pathlib import Path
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
    '"%{time_total} %{size_download}\\n" --max-time 120 '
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

paths = [Path(value) for value in sys.argv[1:]]
require(paths, 'the current evidence batch must not be empty')
require(len(set(paths)) == len(paths), 'duplicate evidence path in current batch')
revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
for path in paths:
    require(not path.is_absolute() and '..' not in path.parts, (str(path), 'unsafe path'))
    require(path.parent == Path('docs/superpowers/specs'), (str(path), 'unexpected directory'))
    require(path.is_file(), (str(path), 'missing evidence file'))
    require(path.name in expected_by_name, (str(path), 'missing scenario expectations'))
    requires_current_revision = not byte_identical_to_head(path)
    scenario, transport, flows, path_label = expected_by_name[path.name]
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

Expected: only complete five-run files in the explicit current batch with sequential run numbers, scenario-specific path labels, 64 MiB per-flow payloads, finite numeric metadata, exact sanitized commands, and elapsed-wall-time aggregate throughput are committed. New, deleted/recreated, and modified tracked files must match current `HEAD` in both checkout and measured-binary revisions; only tracked files byte-identical to their `HEAD` blob receive the historical stale-revision exemption, with the same schema/scenario checks in both cases. Empty batches skip commits based only on the batch list, unrelated staged paths reject nonempty batches, and unknown filenames are rejected. Unavailable scenarios remain not verified instead of creating empty evidence.

- [ ] **Step 7: Close the ownership-aware cleanup path**

The `EXIT` trap is the cleanup path after both successful and failed scenarios. On normal completion, invoke the same guarded function and then disarm the trap; on any failure, let the trap run instead of issuing separate unconditional deletes:

```bash
cleanup_perf_target
trap - EXIT
```

Expected: only the test Service and deployment UIDs actually captured by Step 1 are deleted with server-side preconditions. Pre-existing names abort Step 1 with both ownership flags at zero; same-name replacements fail the UID precondition rather than being deleted. No path removes the traffic manager, a pre-existing workload, or an unrelated listener/process.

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
git diff --check f8ec08787
python3 - <<'PY'
import subprocess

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
authorized_cancellation_paths = {
    'pkg/localproxy/socks5.go',
    'pkg/localproxy/httpconnect.go',
    'docs/21-local-proxy.md',
}
allowed = measurement_paths | authorized_cancellation_paths
changed = set(subprocess.check_output(
    ['git', 'diff', '--name-only', 'f8ec08787'], text=True,
).splitlines())
unexpected = sorted(changed - allowed)
if unexpected:
    raise ValueError(f'unauthorized paths in measurement branch: {unexpected}')
PY
git status --short
git diff --name-only f8ec08787
```

Expected: no whitespace errors; only this implementation plan, benchmark, runner, performance evidence, and the separately authorized `pkg/localproxy/socks5.go`, `pkg/localproxy/httpconnect.go`, and `docs/21-local-proxy.md` cancellation changes appear. Every other production source, `cmd/`, tunnel, generated protobuf, and generated Syncthing asset change is rejected.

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
