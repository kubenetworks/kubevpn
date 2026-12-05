#!/usr/bin/env bash
set -euo pipefail

deadline_seconds="${POD_WAIT_DEADLINE_SECONDS:-900}"
interval_seconds="${POD_WAIT_INTERVAL_SECONDS:-30}"
diagnostic_timeout_seconds="${POD_DIAGNOSTIC_TIMEOUT_SECONDS:-10}"

validate_positive_integer() {
  local name="$1"
  local value="$2"
  if [[ ! "$value" =~ ^[1-9][0-9]*$ ]] ||
    (( ${#value} > 10 )) ||
    { (( ${#value} == 10 )) && [[ "$value" > "2147483647" ]]; }; then
    echo "::error::${name} must be a positive integer no greater than 2147483647 (got '${value}')" >&2
    exit 1
  fi
}

validate_positive_integer POD_WAIT_DEADLINE_SECONDS "$deadline_seconds"
validate_positive_integer POD_WAIT_INTERVAL_SECONDS "$interval_seconds"
validate_positive_integer POD_DIAGNOSTIC_TIMEOUT_SECONDS "$diagnostic_timeout_seconds"

run_with_timeout() {
  local timeout_seconds="$1"
  shift

  "$@" &
  local command_pid=$!
  (
    local timer_pid=""
    local grace_pid=""
    trap '
      if [[ -n "$timer_pid" ]]; then
        kill -TERM "$timer_pid" 2>/dev/null || true
        wait "$timer_pid" 2>/dev/null || true
      fi
      if [[ -n "$grace_pid" ]]; then
        kill -TERM "$grace_pid" 2>/dev/null || true
        wait "$grace_pid" 2>/dev/null || true
      fi
      exit 0
    ' TERM INT

    sleep "$timeout_seconds" &
    timer_pid=$!
    if wait "$timer_pid" 2>/dev/null; then
      kill -TERM "$command_pid" 2>/dev/null || true
      # TERM lets well-behaved commands clean up. KILL bounds commands that
      # ignore it, while the trap above lets the caller reap both sleeps.
      sleep 1 &
      grace_pid=$!
      if wait "$grace_pid" 2>/dev/null; then
        kill -KILL "$command_pid" 2>/dev/null || true
      fi
    fi
  ) &
  local watchdog_pid=$!

  local status=0
  wait "$command_pid" || status=$?
  kill -TERM "$watchdog_pid" 2>/dev/null || true
  wait "$watchdog_pid" 2>/dev/null || true
  return "$status"
}

fail_wait() {
  echo "::error::pods did not become ready within ${deadline_seconds}s"
  run_with_timeout "$diagnostic_timeout_seconds" kubectl get pods -A -o wide || true
  run_with_timeout "$diagnostic_timeout_seconds" kubectl describe pods -A || true
  exit 1
}

start=$SECONDS
while true; do
  remaining=$((deadline_seconds - (SECONDS - start)))
  if (( remaining <= 0 )); then
    fail_wait
  fi

  attempt_timeout="$interval_seconds"
  if (( remaining < attempt_timeout )); then
    attempt_timeout="$remaining"
  fi

  wait_succeeded=false
  if run_with_timeout "$attempt_timeout" kubectl wait --for=condition=Ready pods --all --timeout="${attempt_timeout}s"; then
    wait_succeeded=true
  fi

  # Check the total budget after both successful and failed attempts. A command
  # that handles TERM and exits zero at the deadline is still too late.
  if (( SECONDS - start >= deadline_seconds )); then
    fail_wait
  fi
  if [[ "$wait_succeeded" == true ]]; then
    exit 0
  fi

  sleep_seconds=2
  remaining=$((deadline_seconds - (SECONDS - start)))
  if (( remaining < sleep_seconds )); then
    sleep_seconds="$remaining"
  fi
  sleep "$sleep_seconds"
done
