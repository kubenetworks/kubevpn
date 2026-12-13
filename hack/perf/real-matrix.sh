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
MACHINE="${MACHINE:-not-applicable}"
HARDWARE="${HARDWARE:-not-applicable}"
KUBEVPN_VERSION="${KUBEVPN_VERSION:-not-applicable}"
KUBEVPN_REVISION="${KUBEVPN_REVISION:-not-applicable}"
PATH_LABEL="${PATH_LABEL:-not-applicable}"

case "$SCENARIO:$TRANSPORT" in
  cluster:port-forward|cluster:ssh|crossclient:port-forward)
    [[ -z "$PROXY_URL" ]] || { echo "PROXY_URL is allowed only for proxy-out" >&2; exit 2; }
    ;;
  proxy-out:host-egress|proxy-out:cluster-connector)
    [[ -n "$PROXY_URL" ]] || { echo "proxy-out requires a nonempty PROXY_URL" >&2; exit 2; }
    ;;
  *)
    echo "unsupported SCENARIO/TRANSPORT combination: $SCENARIO/$TRANSPORT" >&2
    exit 2
    ;;
esac

# Never allow ambient curl proxy configuration to select the measured transport.
unset http_proxy https_proxy all_proxy no_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY

[[ "$RUNS" =~ ^[1-9][0-9]*$ ]] || { echo "RUNS must be a positive integer" >&2; exit 2; }
[[ "$FLOWS" =~ ^[1-9][0-9]*$ ]] || { echo "FLOWS must be a positive integer" >&2; exit 2; }
[[ "$EXPECTED_PAYLOAD_BYTES" =~ ^(0|[1-9][0-9]*)$ ]] || { echo "EXPECTED_PAYLOAD_BYTES must be a non-negative integer" >&2; exit 2; }
[[ "$RTT_MS" =~ ^[0-9]+([.][0-9]+)?$ ]] || { echo "RTT_MS must be a non-negative number" >&2; exit 2; }
[[ -n "$CLUSTER_CONTEXT" ]] || { echo "CLUSTER_CONTEXT must not be empty" >&2; exit 2; }
[[ -n "$TLS" ]] || { echo "TLS must not be empty" >&2; exit 2; }
[[ -n "$OBFUSCATION" ]] || { echo "OBFUSCATION must not be empty" >&2; exit 2; }
[[ -n "$MACHINE" ]] || { echo "MACHINE must not be empty" >&2; exit 2; }
[[ -n "$HARDWARE" ]] || { echo "HARDWARE must not be empty" >&2; exit 2; }
[[ -n "$KUBEVPN_VERSION" ]] || { echo "KUBEVPN_VERSION must not be empty" >&2; exit 2; }
[[ -n "$KUBEVPN_REVISION" ]] || { echo "KUBEVPN_REVISION must not be empty" >&2; exit 2; }
[[ -n "$PATH_LABEL" ]] || { echo "PATH_LABEL must not be empty" >&2; exit 2; }
for tool in curl python3 git go pgrep; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 2; }
done

python3 - "$RTT_MS" <<'PY'
import math
import sys
rtt_ms = float(sys.argv[1])
if not math.isfinite(rtt_ms) or rtt_ms < 0:
    raise SystemExit("RTT_MS must be finite and non-negative")
PY

# Bash noclobber uses exclusive creation, so competing runners cannot share evidence.
if ! (set -o noclobber; : >"$OUTPUT") 2>/dev/null; then
  echo "refusing to create output; path exists or is not writable" >&2
  exit 2
fi
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
python_pid=''
forward_to_python() {
  local status="$1"
  local signal_name="$2"
  local worker child attempt job_pid
  local workers=()
  local children=()
  trap '' TERM INT
  if [[ -n "$python_pid" ]]; then
    workers=("$python_pid")
  else
    for job_pid in $(jobs -pr); do
      workers+=("$job_pid")
    done
  fi
  if ((${#workers[@]} == 0)); then
    exit "$status"
  fi

  # An async worker can inherit SIGINT ignored until Python installs handlers.
  # Retry briefly instead of losing the only forwarded signal in that window.
  for ((attempt = 0; attempt < 40; attempt++)); do
    local any_live=0
    for worker in "${workers[@]}"; do
      if kill -0 "$worker" 2>/dev/null; then
        any_live=1
        kill -s "$signal_name" "$worker" 2>/dev/null || true
      fi
    done
    ((any_live)) || break
    sleep 0.05
  done

  for worker in "${workers[@]}"; do
    if kill -0 "$worker" 2>/dev/null; then
      for child in $(pgrep -P "$worker" 2>/dev/null || true); do
        children+=("$child")
      done
    fi
  done
  if ((${#children[@]})); then
    for child in "${children[@]}"; do
      kill -KILL "$child" 2>/dev/null || true
    done
  fi
  for worker in "${workers[@]}"; do
    kill -KILL "$worker" 2>/dev/null || true
  done
  for worker in "${workers[@]}"; do
    wait "$worker" 2>/dev/null || true
  done
  exit "$status"
}
trap 'forward_to_python 143 TERM' TERM
trap 'forward_to_python 130 INT' INT
revision="$(git rev-parse HEAD)"
platform="$(uname -srm)"
go_version="$(go version)"
export SCENARIO TRANSPORT TARGET_URL PROXY_URL EXPECTED_PAYLOAD_BYTES
export CLUSTER_CONTEXT RTT_MS TLS OBFUSCATION revision platform go_version
export MACHINE HARDWARE KUBEVPN_VERSION KUBEVPN_REVISION PATH_LABEL

for ((run = 1; run <= RUNS; run++)); do
  python3 - "$workdir" "$FLOWS" "$run" >>"$OUTPUT" <<'PY' &
import json
import math
import os
import pathlib
import signal
import subprocess
import sys
import time

workdir = pathlib.Path(sys.argv[1])
flows, run = map(int, sys.argv[2:4])
rtt_ms = float(os.environ["RTT_MS"])
if not math.isfinite(rtt_ms) or rtt_ms < 0:
    raise SystemExit("RTT_MS must be finite and non-negative")
command = [
    "curl", "--disable", "--fail", "--silent", "--output", "/dev/null",
    "--write-out", "%{time_total} %{size_download}\n", "--max-time", "120",
]
if os.environ["PROXY_URL"]:
    command.extend(["--noproxy", "", "--proxy", os.environ["PROXY_URL"]])
else:
    command.extend(["--proxy", "", "--noproxy", "*"])
command.append(os.environ["TARGET_URL"])
curl_env = {
    key: value for key, value in os.environ.items()
    if key.lower() not in {"http_proxy", "https_proxy", "all_proxy", "no_proxy"}
}

exiting_on_signal = False

def exit_on_signal(signum, _frame):
    global exiting_on_signal
    if exiting_on_signal:
        return
    exiting_on_signal = True
    raise SystemExit(128 + signum)

signal.signal(signal.SIGTERM, exit_on_signal)
signal.signal(signal.SIGINT, exit_on_signal)

processes = []
launch_signals = {signal.SIGTERM, signal.SIGINT}
try:
    started_ns = time.monotonic_ns()
    for flow in range(1, flows + 1):
        with (workdir / str(flow)).open("w") as output:
            signal.pthread_sigmask(signal.SIG_BLOCK, launch_signals)
            try:
                process = subprocess.Popen(
                    command, stdout=output, stderr=subprocess.DEVNULL, env=curl_env,
                )
                processes.append(process)
            finally:
                signal.pthread_sigmask(signal.SIG_UNBLOCK, launch_signals)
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
except BaseException:
    running = [process for process in processes if process.poll() is None]
    for process in running:
        try:
            process.terminate()
        except OSError:
            pass
    deadline = time.monotonic() + 1.0
    for process in running:
        try:
            process.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            pass
    for process in running:
        if process.poll() is None:
            try:
                process.kill()
            except OSError:
                pass
    for process in processes:
        process.wait()
    raise
if status:
    raise SystemExit(status)

rows = []
for flow in range(1, flows + 1):
    seconds, size = (workdir / str(flow)).read_text().strip().split()
    rows.append((float(seconds), int(size)))
if not rows or any(not math.isfinite(seconds) or seconds <= 0 or size <= 0 for seconds, size in rows):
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
    "machine": os.environ["MACHINE"],
    "hardware": os.environ["HARDWARE"],
    "go_version": os.environ["go_version"],
    "kubevpn_version": os.environ["KUBEVPN_VERSION"],
    "kubevpn_revision": os.environ["KUBEVPN_REVISION"],
    "path_label": os.environ["PATH_LABEL"],
    "cluster_context": os.environ["CLUSTER_CONTEXT"],
    "rtt_ms": rtt_ms,
    "tls": os.environ["TLS"],
    "obfuscation": os.environ["OBFUSCATION"],
    "command": (
        'curl --disable --fail --silent --output /dev/null --write-out '
        '"%{time_total} %{size_download}\\n" --max-time 120 '
        '[direct: --proxy "" --noproxy "*"; explicit: --noproxy "" --proxy PROXY_URL] '
        'TARGET_URL; URL values omitted'
    ),
    "run": run,
    "flows": flows,
    "expected_payload_bytes": expected_bytes,
    "wall_seconds": wall_seconds,
    "total_bytes": total_bytes,
    "aggregate_MBps": total_bytes / wall_seconds / 1_000_000,
    "request_seconds": [seconds for seconds, _ in rows],
}
print(json.dumps(result, sort_keys=True, allow_nan=False))
PY
  python_pid=$!
  worker_status=0
  while true; do
    set +e
    wait "$python_pid"
    wait_status=$?
    set -e
    if kill -0 "$python_pid" 2>/dev/null; then
      continue
    fi
    worker_status=$wait_status
    break
  done
  python_pid=''
  if ((worker_status != 0)); then
    exit "$worker_status"
  fi
done
