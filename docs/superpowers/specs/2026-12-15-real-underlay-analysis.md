# Real Connect Underlay Analysis — 2026-12-15

## Scope

Measurements use the provided `default` cluster, client `bin/kubevpn` built from
`4a3aa3fb754b4f12b95ccbf62c1bdc9bd6ad5cc6`, an independent 64 MiB BusyBox HTTP
payload, and a second isolated Linux client in Docker. The local client runs on a
MacBookPro18,1 (Apple M1 Pro, darwin/arm64). Port-forward uses the traffic manager
in namespace `default`; TLS and obfuscation are enabled.

These are real-environment results, not loopback projections. No production
performance change is retained from these experiments.

## Measured results

| Path | Samples | Median aggregate MB/s | Range | Total bytes per run |
|---|---:|---:|---:|---:|
| macOS → Service, SPDY, 1 flow | 5 | 0.394 | 0.390–0.396 | 64 MiB |
| macOS → Service, 8 flows | 5 | 0.392 | 0.355–0.394 | 64 MiB total |
| macOS → Pod IP, 1 flow | 5 | 0.392 | 0.387–0.395 | 64 MiB |
| macOS → Service, WebSocket, 1 flow | 5 | 0.392 | 0.388–0.394 | 64 MiB |
| Client A → client B TUN IP | 5 | 0.383 | 0.382–0.383 | 64 MiB |

The multi-flow test uses eight 8 MiB responses per run, preserving the same
64 MiB total per run as the single-flow test.

Raw JSONL evidence is stored beside this document:

- `2026-12-14-real-cluster-port-forward-1.jsonl`
- `2026-12-14-real-cluster-port-forward-8.jsonl`
- `2026-12-14-real-cluster-pod-port-forward-1.jsonl`
- `2026-12-15-real-cluster-websocket-1.jsonl`
- `2026-12-15-real-crossclient-port-forward-1.jsonl`

## Independent underlay controls

The same node was used to create a 64 MiB file and access the Service directly:

```text
node_to_service_bytes=67108864
node_to_service_seconds=0.410983
node_to_service_speed=163288661 bytes/s (163.29 MB/s)
```

Downloading that file directly from the node to macOS with SCP took:

```text
159.74 seconds for 64 MiB, approximately 0.40 MB/s
```

The direct SCP underlay is therefore the same order of magnitude and practically
the same rate as the KubeVPN paths. The cluster itself can serve the payload more
than 400 times faster than the remote link can carry it.

## Interpretation

- The macOS-to-node remote link is the limiting factor.
- Port-forward SPDY and WebSocket produce indistinguishable median throughput.
- Eight flows do not increase aggregate throughput; application concurrency does
  not remove the underlay cap.
- Inter-client traffic has the same underlay-bound behavior and cannot be fixed by
  changing gVisor or route locking.
- The built-in SSH data plane fell back to port-forward because the root daemon
  could not connect to `47.115.161.30:22` (I/O timeout). A manual user-context SSH
  tunnel did work, but this is not a completed SSH A/B measurement.

One WebSocket RTT sample set had an outlier (mean 46.918 ms with one 151.921 ms
response), so no latency improvement is inferred from that set. The earlier
Service and Pod samples averaged 21.843 ms and 21.013 ms; inter-client averaged
41.505 ms.

## Public-path and alternate-route checks

A public Cloudflare download of 50,000,000 bytes completed in 6.392668 seconds at
7,821,460 bytes/s (7.82 MB/s), approximately 20 times the node-to-Mac SCP rate.
The bottleneck is therefore specific to the node path, not a blanket limit on all
outbound traffic from this machine.

Two existing alternate SSH routes were checked without changing the active VPN:

- `prod` (`120.76.96.23:22`) timed out before a ProxyJump measurement could start.
- `jump` (`jumpecs-hl.byted.org`) could not be resolved by the local resolver.

No usable alternate underlay was available in the tested configuration.

## Decision

Do not retain further buffer, framing, or protocol changes based on this
environment. Improving the underlay route, ISP path, region, or host connectivity
is required before additional data-plane tuning can be evaluated meaningfully.
After that changes, repeat the same binary-matched A/B matrix and require both
Pod/Service and inter-client targets to pass the approved performance gates.
