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
