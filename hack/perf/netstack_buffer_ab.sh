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
