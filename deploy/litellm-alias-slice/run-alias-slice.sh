#!/usr/bin/env bash
# Vertical slice: Go-chosen alias enforced in LiteLLM Proxy (plugin narrows to chosen set),
# verify alias invariants under retries and parallelism (no alias change by retry/fallback escape).
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE="ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"

docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull "$IMAGE"
mkdir -p "$REPO/build/diagnostics"
LOG="$REPO/build/diagnostics/litellm-alias-slice-$(date +%Y%m%d-%H%M%S).log"
echo "Running alias-slice probe, log: $LOG" | tee "$LOG"
python3 "$REPO/deploy/litellm-alias-slice/probe.py" 2>&1 | tee -a "$LOG"
status=${PIPESTATUS[0]}
echo "Exit: $status" | tee -a "$LOG"
exit "$status"
