# Traffic-manager debug logging performance evidence

## Result

On 2026-12-15, a real kind A/B experiment compared the existing traffic-manager
argument list `server --debug` with `server` (no manager debug logging). Each
record contains five 64 MiB, single-flow downloads; the values below are the exact
medians of the `aggregate_MBps` samples in the preserved JSONL records.

| Path | Baseline: `server --debug` (MB/s) | Optimized: `server` (MB/s) | Optimized / baseline |
|---|---:|---:|---:|
| macOS client → Kubernetes Service | 37.22708307806772 | 93.992632920123 | 2.52x |
| client A → client B | 46.51325969375786 | 73.43539687628919 | 1.5788056429453883 (1.58x) |

The unrounded Service ratio is 2.524845492810008. These are measured kind results,
not projected production gains.

## Root-cause evidence

`pkg/cluster/manager/resources.go` unconditionally generated the manager container
with `Args: []string{"server", "--debug"}`. That enabled debug formatting and
per-packet logging regardless of the connecting user's debug intent. The manager
CPU profile captured during the investigation attributed **18% of CPU time to
`fmt.(*pp).doPrintf`**, supporting synchronous log formatting as a material cost in
the data path.

The production change is deliberately limited to conditional argument generation
using explicit request intent:

```go
args := []string{"server"}
if debug {
    args = append(args, "--debug")
}
```

The default manager runs `server` after both fresh creation and actual image upgrade,
preserving the measured performance improvement. This default non-debug behavior for
newly created and upgraded managers remains unchanged and is the performance fix.
Explicit CLI debug intent is **not globally disabled**: `ensureControlSession` derives
`ConnectOptions.ManagerDebug` from `ConnectRequest.Level`, and manager creation and
`manager.Upgrade` pass it to deployment generation, so `kubevpn connect --debug` produces
`server --debug` on fresh creation or actual image upgrade.

These are the only two operations that apply manager debug args. Reusing an existing
manager never compares or rewrites args, patches its Deployment, or triggers a rollout;
a same-version manager returns from `UpgradeDeploy` without calling `manager.Upgrade`.
Reuse also preserves Helm ownership of a Helm-installed manager. An already-registered
connection skips manager creation and upgrade and retains its existing control session.
A new connection never replaces an existing session's persisted debug intent; on manager-reuse
and same-version paths, different debug intent also leaves the running manager args unchanged.

Daemon replay preserves the original intent in the persisted `RequestRaw.Level`;
`ManagerDebug` itself has `json:"-"` and is reconstructed from that request rather than
stored as a second source of truth. Replay alone does not toggle debug for already-running
manager state: only fresh creation or an actual image upgrade applies the replayed intent
to generated args. No command-line interface, local proxy, tunnel protocol, or other
Kubernetes resource behavior is changed by this fix.

## Real kind configuration

The four JSONL records share the following configuration unless noted otherwise:

- Cluster context: `kind-kubecap-gap-functional` (a real kind cluster, not the
  in-process loopback fixture).
- Host: Apple M1 Pro, `MacBookPro18,1`, Darwin 24.6.0 arm64.
- Go: `go1.26.5 darwin/arm64`; KubeVPN version `v2.13.0`.
- Recorded KubeVPN revision: `4a3aa3fb754b4f12b95ccbf62c1bdc9bd6ad5cc6`.
- Recorded result-set revision: `41dd9febe5c0c293e401919741187a8c79653ae2`.
- Transport: Kubernetes `port-forward`; TLS enabled; obfuscation enabled.
- Workload: one flow, 67,108,864 bytes (64 MiB) per download, five runs per record.
- Client-to-Service recorded RTT: 1.0 ms for the baseline and 5.761 ms without
  manager debug. This difference is retained rather than hidden; the optimized
  result was faster despite the higher recorded RTT.
- Inter-client recorded RTT: 3.531 ms in both records.

The download command recorded in every row is:

```text
curl --disable --fail --silent --output /dev/null --write-out "%{time_total} %{size_download}\n" --max-time 600 [direct: --proxy "" --noproxy "*"; explicit: --noproxy "" --proxy PROXY_URL] TARGET_URL
```

Target URL values are omitted in the source records. The inter-client baseline
includes one 1.579 MB/s outlier; the requested median is calculated over all five
samples without discarding it.

## Raw evidence

- [kind-cluster-port-forward-1.jsonl](2026-12-15-kind-cluster-port-forward-1.jsonl) —
  Service baseline with manager debug.
- [kind-cluster-no-manager-debug-1.jsonl](2026-12-15-kind-cluster-no-manager-debug-1.jsonl) —
  Service result without manager debug.
- [kind-crossclient-port-forward-1.jsonl](2026-12-15-kind-crossclient-port-forward-1.jsonl) —
  inter-client baseline with manager debug.
- [kind-crossclient-no-manager-debug-1.jsonl](2026-12-15-kind-crossclient-no-manager-debug-1.jsonl) —
  inter-client result without manager debug.

## Verification boundary

The evidence verifies this specific real kind, macOS, single-flow, port-forward,
TLS/obfuscation-enabled configuration. **All other real environments remain
unverified.** In particular, no SSH-transport, WAN, cloud-Kubernetes, Linux or
Windows client, native-TUN, multi-flow, latency, or universal production speedup is
claimed. The regression tests verify argument generation; they are not new
throughput measurements.
