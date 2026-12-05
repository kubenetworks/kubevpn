#!/usr/bin/env bash
set -euo pipefail

deadline_seconds="${POD_WAIT_DEADLINE_SECONDS:-900}"
interval_seconds="${POD_WAIT_INTERVAL_SECONDS:-30}"
start=$SECONDS

until kubectl wait --for=condition=Ready pods --all --timeout="${interval_seconds}s"; do
  if (( SECONDS - start >= deadline_seconds )); then
    echo "::error::pods did not become ready within ${deadline_seconds}s"
    kubectl get pods -A -o wide || true
    kubectl describe pods -A || true
    exit 1
  fi
  sleep 2
done
