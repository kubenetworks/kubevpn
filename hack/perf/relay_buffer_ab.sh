#!/usr/bin/env bash
set -euo pipefail

root=${RELAY_BUFFER_ROOT:-.superpowers/relay-buffer}
selection=${RELAY_BUFFER_SELECTION:-.superpowers/relay-buffer-selection.txt}
selected=${RELAY_BUFFER_SELECTED:-.superpowers/selected-buffer-kib.txt}
pairs=${RELAY_BUFFER_PAIRS:-5}
time_wait_timeout=${RELAY_BUFFER_TIME_WAIT_TIMEOUT:-120}
fixture_path=pkg/localproxy/relay_bench_test.go
fixture_metadata=docs/superpowers/specs/2026-12-12-localproxy-performance-baseline-fixture.txt

# A failed rerun must never leave a previous decision available for consumption.
rm -f "$selection" "$selected"
rm -rf "$root"
mkdir -p "$root" "$(dirname "$selection")" "$(dirname "$selected")"

if ! [[ $pairs =~ ^[0-9]+$ ]] || ((pairs < 5)); then
  printf 'RELAY_BUFFER_PAIRS must be an integer of at least five\n' >&2
  exit 2
fi
if ! [[ $time_wait_timeout =~ ^[0-9]+$ ]]; then
  printf 'RELAY_BUFFER_TIME_WAIT_TIMEOUT must be a non-negative integer\n' >&2
  exit 2
fi
for tool in benchstat go git netstat python3; do
  command -v "$tool" >/dev/null || {
    printf 'required tool not found: %s\n' "$tool" >&2
    exit 2
  }
done
if [[ ! -x /usr/bin/time ]]; then
  printf 'required tool not found: /usr/bin/time\n' >&2
  exit 2
fi

expected_fixture_blob=$(python3 -c '
import pathlib
import sys
values = dict(line.split("=", 1) for line in pathlib.Path(sys.argv[1]).read_text().splitlines() if "=" in line)
print(values["fixture_git_blob"])
' "$fixture_metadata")
source_git_revision=$(git rev-parse HEAD)
fixture_git_blob=$(git hash-object "$fixture_path")
if [[ $fixture_git_blob != "$expected_fixture_blob" ]]; then
  printf 'accepted fixture blob mismatch: got %s, expected %s\n' \
    "$fixture_git_blob" "$expected_fixture_blob" >&2
  exit 1
fi

{
  printf 'captured_at_utc=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf 'source_git_revision=%s\n' "$source_git_revision"
  printf 'fixture_path=%s\n' "$fixture_path"
  printf 'fixture_git_blob=%s\n' "$fixture_git_blob"
  printf 'accepted_fixture_metadata=%s\n' "$fixture_metadata"
  printf 'matched_pairs_per_candidate=%s\n' "$pairs"
  printf 'macos_time_command=/usr/bin/time -l -o TIME_FILE\n'
  printf 'portable_time_command=/usr/bin/time -p -o TIME_FILE\n'
} >"$root/provenance.txt"

write_provenance_header() {
  printf 'source_git_revision=%s\n' "$source_git_revision"
  printf 'fixture_path=%s\n' "$fixture_path"
  printf 'fixture_git_blob=%s\n' "$fixture_git_blob"
}

verify_provenance() {
  local current_revision current_blob
  current_revision=$(git rev-parse HEAD)
  current_blob=$(git hash-object "$fixture_path")
  if [[ $current_revision != "$source_git_revision" || $current_blob != "$fixture_git_blob" ]]; then
    printf 'mid-matrix provenance change: revision %s -> %s, fixture %s -> %s\n' \
      "$source_git_revision" "$current_revision" "$fixture_git_blob" "$current_blob" >&2
    return 1
  fi
}

run_timed() {
  local size=$1 benchmark=$2 benchtime=$3 output=$4 time_file=$5
  local time_format=-p
  if [[ $(uname -s) == Darwin ]]; then
    time_format=-l
  fi
  verify_provenance
  /usr/bin/time "$time_format" -o "$time_file" \
    env KUBEVPN_BENCH_RELAY_BUFFER_SIZE="$size" \
    go test ./pkg/localproxy -run '^$' -bench "$benchmark" \
    -benchmem -benchtime="$benchtime" -count=1 >>"$output"
  verify_provenance
}

throughput_scenarios=(
  'host-egress/socks5/flows=1'
  'host-egress/socks5/flows=8'
  'host-egress/http-connect/flows=1'
  'host-egress/http-connect/flows=8'
  'cluster-connector/socks5/flows=1'
  'cluster-connector/socks5/flows=8'
  'cluster-connector/http-connect/flows=1'
  'cluster-connector/http-connect/flows=8'
)

run_throughput() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  local dir="$root/$candidate"
  local result_set="$dir/$variant-$pair.txt"
  mkdir -p "$dir"
  write_provenance_header >"$result_set"
  printf 'candidate_kib=%s\nvariant=%s\npair=%s\nphase=throughput\n' \
    "$candidate" "$variant" "$pair" >>"$result_set"
  local index scenario time_file
  for ((index = 1; index <= ${#throughput_scenarios[@]}; index++)); do
    scenario=${throughput_scenarios[index - 1]}
    time_file="$dir/$variant-$pair-throughput-${index}.time.txt"
    run_timed "$size" "^BenchmarkRelayBufferThroughput/${scenario}$" 2s \
      "$result_set" "$time_file"
  done
}

time_wait_count() {
  netstat -an -p tcp | python3 -c '
import sys
print(sum(line.startswith("tcp") and line.split()[-1] == "TIME_WAIT" for line in sys.stdin))
'
}

wait_for_time_wait() {
  local candidate=$1 variant=$2 pair=$3
  local deadline=$((SECONDS + time_wait_timeout))
  local count
  while true; do
    count=$(time_wait_count)
    printf 'candidate=%s variant=%s pair=%s time_wait=%s\n' \
      "$candidate" "$variant" "$pair" "$count" >>"$root/timewait.log"
    if ((count <= 10)); then
      return 0
    fi
    if ((SECONDS >= deadline)); then
      printf 'TIME_WAIT=%d exceeds 10 before Connect after %ds bounded poll\n' \
        "$count" "$time_wait_timeout" >&2
      return 1
    fi
    sleep 1
  done
}

run_connect() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  local dir="$root/$candidate"
  local result_set="$dir/$variant-$pair.txt"
  if [[ ! -f $result_set ]]; then
    printf 'missing Throughput result set before Connect: %s\n' "$result_set" >&2
    return 1
  fi
  printf 'phase=connect\n' >>"$result_set"
  wait_for_time_wait "$candidate" "$variant" "$pair"
  run_timed "$size" '^BenchmarkRelayBufferConnect$' 200x \
    "$result_set" "$dir/$variant-$pair-connect.time.txt"
}

run_matrix() {
  local candidate pair
  for candidate in 16 64 128 256 512; do
    for ((pair = 1; pair <= pairs; pair++)); do
      if ((pair % 2 == 1)); then
        run_throughput "$candidate" control 32 "$pair"
        run_throughput "$candidate" candidate "$candidate" "$pair"
      else
        run_throughput "$candidate" candidate "$candidate" "$pair"
        run_throughput "$candidate" control 32 "$pair"
      fi
    done
  done

  for candidate in 16 64 128 256 512; do
    for ((pair = 1; pair <= pairs; pair++)); do
      if ((pair % 2 == 1)); then
        run_connect "$candidate" control 32 "$pair"
        run_connect "$candidate" candidate "$candidate" "$pair"
      else
        run_connect "$candidate" candidate "$candidate" "$pair"
        run_connect "$candidate" control 32 "$pair"
      fi
    done
  done
}

run_matrix
verify_provenance
python3 hack/perf/relay_buffer_select.py "$root" | tee "$root/selection-output.txt"
mv "$root/selection-output.txt" "$selection"
