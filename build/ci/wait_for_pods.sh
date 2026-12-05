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

  local timeout_dir
  if ! timeout_dir=$(mktemp -d "${TMPDIR:-/tmp}/kubevpn-wait.XXXXXXXXXX"); then
    echo "::error::mktemp -d failed while creating a watchdog directory" >&2
    return 125
  fi
  local marker="${timeout_dir}/timed-out"

  "$@" &
  local command_pid=$!
  (
    local timer_pid=""
    local grace_pid=""
    local cancel_requested=false
    local timed_out=false

    cleanup_sleeps() {
      if [[ -n "$timer_pid" ]]; then
        kill -TERM "$timer_pid" 2>/dev/null || true
        wait "$timer_pid" 2>/dev/null || true
      fi
      if [[ -n "$grace_pid" ]]; then
        kill -TERM "$grace_pid" 2>/dev/null || true
        wait "$grace_pid" 2>/dev/null || true
      fi
    }
    finish_cancellation() {
      cleanup_sleeps
      if [[ "$timed_out" == true && ! -e "$marker" ]]; then
        exit 125
      fi
      exit 0
    }

    # Defer cancellation until the sleep PID is registered. Otherwise main's
    # cleanup TERM can win the race and leave an unreaped sleep behind.
    trap 'cancel_requested=true' TERM INT
    sleep "$timeout_seconds" &
    timer_pid=$!
    trap 'finish_cancellation' TERM INT
    if [[ "$cancel_requested" == true ]]; then
      finish_cancellation
    fi

    if wait "$timer_pid" 2>/dev/null; then
      timed_out=true
      # noclobber creates the marker atomically in this invocation's private
      # directory. The parent trusts this marker, not the command's exit status.
      if ! (set -o noclobber; printf 'timeout\n' > "$marker") 2>/dev/null; then
        echo "::error::failed to create watchdog timeout marker" >&2
      fi
      kill -TERM "$command_pid" 2>/dev/null || true

      cancel_requested=false
      trap 'cancel_requested=true' TERM INT
      sleep 1 &
      grace_pid=$!
      trap 'finish_cancellation' TERM INT
      if [[ "$cancel_requested" == true ]]; then
        finish_cancellation
      fi
      if wait "$grace_pid" 2>/dev/null; then
        kill -KILL "$command_pid" 2>/dev/null || true
      fi
    fi

    if [[ "$timed_out" == true && ! -e "$marker" ]]; then
      exit 125
    fi
  ) &
  local watchdog_pid=$!

  local status=0
  wait "$command_pid" || status=$?
  kill -TERM "$watchdog_pid" 2>/dev/null || true
  local watchdog_status=0
  wait "$watchdog_pid" 2>/dev/null || watchdog_status=$?

  local timed_out=false
  if [[ -e "$marker" ]]; then
    timed_out=true
  fi
  rm -rf -- "$timeout_dir" || true

  if [[ "$timed_out" == true ]]; then
    return 124
  fi
  if (( watchdog_status == 125 )); then
    echo "::error::watchdog could not record its timeout marker" >&2
    return 125
  fi
  return "$status"
}

if [[ "${1:-}" == "--with-timeout" ]]; then
  if (( $# < 3 )); then
    echo "usage: $0 --with-timeout <seconds> <command...>" >&2
    exit 2
  fi
  validate_positive_integer WITH_TIMEOUT_SECONDS "$2"
  command_timeout="$2"
  shift 2
  command_status=0
  run_with_timeout "$command_timeout" "$@" || command_status=$?
  exit "$command_status"
fi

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
  if (( remaining <= 0 )); then
    fail_wait
  fi
  if (( remaining < sleep_seconds )); then
    sleep_seconds="$remaining"
  fi
  sleep "$sleep_seconds"
done
