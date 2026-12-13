#!/usr/bin/env bash
set -euo pipefail
root=.superpowers/relay-buffer
rm -rf "$root"
mkdir -p "$root"
command -v benchstat >/dev/null || {
  echo 'install benchstat with: go install golang.org/x/perf/cmd/benchstat@latest' >&2
  exit 2
}

run_variant() {
  local candidate=$1 variant=$2 size=$3 pair=$4
  local dir="$root/$candidate"
  mkdir -p "$dir"
  KUBEVPN_BENCH_RELAY_BUFFER_SIZE="$size" go test ./pkg/localproxy -run '^$' \
    -bench 'BenchmarkRelayBufferThroughput$' -benchmem -benchtime=2s -count=1 \
    >"$dir/$variant-$pair.txt"
  local wait_count
  wait_count=$(netstat -an -p tcp | python3 -c 'import sys; print(sum(line.startswith("tcp") and line.split()[-1]=="TIME_WAIT" for line in sys.stdin))')
  if ((wait_count > 10)); then
    printf 'TIME_WAIT=%d exceeds 10 before Connect\n' "$wait_count" >&2
    return 1
  fi
  KUBEVPN_BENCH_RELAY_BUFFER_SIZE="$size" go test ./pkg/localproxy -run '^$' \
    -bench 'BenchmarkRelayBufferConnect$' -benchmem -benchtime=200x -count=1 \
    >>"$dir/$variant-$pair.txt"
}

for candidate in 16 64 128 256 512; do
  for pair in 1 2 3 4 5; do
    if ((pair % 2 == 1)); then
      run_variant "$candidate" control 32 "$pair"
      run_variant "$candidate" candidate "$candidate" "$pair"
    else
      run_variant "$candidate" candidate "$candidate" "$pair"
      run_variant "$candidate" control 32 "$pair"
    fi
  done
done

python3 hack/perf/relay_buffer_select.py "$root" | tee .superpowers/relay-buffer-selection.txt
