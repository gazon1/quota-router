#!/usr/bin/env bash
# End-to-end wiring: Go publisher serves chosen alias decision over HTTP; LiteLLM plugin polls it (ALIAS_GO_URL) and enforces it.
# Verifies retry and parallel checks on this wired path (pinned image).
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE="ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"

docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull "$IMAGE"
mkdir -p "$REPO/build/diagnostics"
LOG="$REPO/build/diagnostics/litellm-alias-slice-e2e-$(date +%Y%m%d-%H%M%S).log"
echo "Running alias-slice e2e (Go-published state) probe, log: $LOG" | tee "$LOG"
python3 "$REPO/deploy/litellm-alias-slice/probe_e2e.py" 2>&1 | tee -a "$LOG"
status=${PIPESTATUS[0]}
echo "Exit: $status" | tee -a "$LOG"
exit "$status"
