#!/usr/bin/env bash
set -euo pipefail

[[ -n "${SCENARIO:-}" ]] || { echo "set SCENARIO to cluster, crossclient, or proxy-out" >&2; exit 2; }
[[ -n "${TRANSPORT:-}" ]] || { echo "set TRANSPORT to port-forward, ssh, host-egress, or cluster-connector" >&2; exit 2; }
[[ -n "${TARGET_URL:-}" ]] || { echo "set TARGET_URL to a fixed-size HTTP payload" >&2; exit 2; }
[[ -n "${OUTPUT:-}" ]] || { echo "set OUTPUT to a new JSONL path" >&2; exit 2; }
RUNS="${RUNS:-5}"
FLOWS="${FLOWS:-1}"
PROXY_URL="${PROXY_URL:-}"

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || { echo "RUNS must be a positive integer" >&2; exit 2; }
[[ "$FLOWS" =~ ^[1-9][0-9]*$ ]] || { echo "FLOWS must be a positive integer" >&2; exit 2; }
[[ ! -e "$OUTPUT" ]] || { echo "refusing to overwrite $OUTPUT" >&2; exit 2; }
for tool in curl python3 git; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 2; }
done

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
revision="$(git rev-parse HEAD)"
platform="$(uname -srm)"
touch "$OUTPUT"

for ((run = 1; run <= RUNS; run++)); do
  pids=()
  for ((flow = 1; flow <= FLOWS; flow++)); do
    args=(curl --fail --silent --show-error --output /dev/null
      --write-out '%{time_total} %{size_download}\n' --max-time 120)
    if [[ -n "$PROXY_URL" ]]; then
      args+=(--proxy "$PROXY_URL")
    fi
    "${args[@]}" "$TARGET_URL" >"$workdir/$flow" 2>"$workdir/$flow.err" &
    pids+=("$!")
  done
  status=0
  for pid in "${pids[@]}"; do
    wait "$pid" || status=$?
  done
  if ((status != 0)); then
    for ((flow = 1; flow <= FLOWS; flow++)); do
      if [[ -s "$workdir/$flow.err" ]]; then
        printf 'flow %d: ' "$flow" >&2
        command cat "$workdir/$flow.err" >&2
      fi
    done
    exit "$status"
  fi

  python3 - "$workdir" "$FLOWS" "$SCENARIO" "$TRANSPORT" "$revision" "$platform" "$run" >>"$OUTPUT" <<'PY'
import json
import pathlib
import sys

workdir = pathlib.Path(sys.argv[1])
flows = int(sys.argv[2])
scenario, transport, revision, platform = sys.argv[3:7]
run = int(sys.argv[7])
rows = []
for flow in range(1, flows + 1):
    seconds, size = (workdir / str(flow)).read_text().strip().split()
    rows.append((float(seconds), int(size)))
if not rows or any(size <= 0 for _, size in rows):
    raise SystemExit("empty or invalid response payload")
wall_seconds = max(seconds for seconds, _ in rows)
total_bytes = sum(size for _, size in rows)
result = {
    "scenario": scenario,
    "transport": transport,
    "revision": revision,
    "platform": platform,
    "run": run,
    "flows": flows,
    "wall_seconds": wall_seconds,
    "total_bytes": total_bytes,
    "aggregate_MBps": total_bytes / wall_seconds / 1_000_000,
    "request_seconds": [seconds for seconds, _ in rows],
}
print(json.dumps(result, sort_keys=True))
PY
done
