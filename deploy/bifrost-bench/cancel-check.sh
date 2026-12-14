#!/bin/sh
# The proof that a cancelled request leaves no open upstream request
# (issue #181), against the published image of the gateway.
#
# The proof itself is deploy/bifrost-bench/cancel_proof.py: it runs the
# image of the gateway against the upstream double of the spike, measures
# the early and the middle cancellation while the gateway serves other
# requests, and writes the report of the run.
#
# This script is the entry point of the proof: it names the image of the
# run, the report of the run and the load of the run, and it leaves the
# rest to the harness.
#
# Usage:
#   sh deploy/bifrost-bench/cancel-check.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The proof is Python: the client of the requests is HTTPX and the
# libraries of the proof live in the locked environment of the proofs. The
# environment of the repository is used when it is there, and the Python of
# the machine otherwise.
PYTHON=${PYTHON:-}
if [ -z "$PYTHON" ]; then
  if [ -x "$root/deploy/bifrost_proofs/.venv/bin/python" ]; then
    PYTHON="$root/deploy/bifrost_proofs/.venv/bin/python"
  else
    PYTHON=python3
  fi
fi

report=${CANCEL_REPORT:-docs/fixtures/bifrost/cancellation-report.json}
load=${CANCEL_LOAD:-2}
image=${BIFROST_IMAGE:-$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)}

[ -n "$image" ] || { echo "deploy/bifrost-image.env names no image" >&2; exit 1; }
case $load in
  ''|*[!0-9]*) echo "CANCEL_LOAD must be a positive integer" >&2; exit 1 ;;
esac
[ "$load" -ge 1 ] || { echo "CANCEL_LOAD must be a positive integer" >&2; exit 1; }

exec "$PYTHON" deploy/bifrost-bench/cancel_proof.py \
  --image "$image" \
  --report "$report" \
  --load "$load"

