#!/bin/sh
# The proof that a cancelled request leaves no open upstream request
# (issue #181), against the published image of the gateway.
#
# The proof runs the real image by its digest with the upstream double of the
# spike (deploy/bifrost-spike/stub.py). The double counts the calls it got,
# the streams it finished and the connections that broke in the middle of a
# stream, so the cancellation is measured on the side of the provider and not
# only on the side of the client.
#
# Two cancellations are measured:
#   early: the caller goes away before the first chunk of the answer;
#   mid:   the caller goes away after the first chunk of the answer.
#
# Usage:
#   sh deploy/bifrost-bench/cancel-check.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

spike=deploy/bifrost-spike
# The report of the run. The committed fixture is the default of a local
# run; the CI names its own file, so a run never writes into the tree.
report=${CANCEL_REPORT:-docs/fixtures/bifrost/cancellation-report.json}
gateway_port=${GATEWAY_PORT:-18082}
stub_port=${STUB_PORT:-19091}
image=${BIFROST_IMAGE:-$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)}
digest=${BIFROST_DIGEST-$(sed -n 's/^BIFROST_DIGEST=//p' deploy/bifrost-image.env)}
# The digest of the run is the digest of the image it ran against. A local
# build has none: the report names the image that ran and stays without a
# digest, so a proof of a local build is never presented as a proof of the
# published artifact. The caller may name the digest itself.
if [ -z "${BIFROST_DIGEST+x}" ]; then
  case "$image" in
    *@sha256:*) digest="${image##*@sha256:}" ;;
    *) digest="" ;;
  esac
fi
container=bifrost-cancel-proof
work=$(mktemp -d)
stub_pid=

cleanup() {
  status=$?
  [ -n "$stub_pid" ] && kill "$stub_pid" 2>/dev/null || true
  docker rm -f "$container" >/dev/null 2>&1 || true
  exit $status
}
trap cleanup EXIT INT TERM

[ -n "$image" ] || { echo "deploy/bifrost-image.env names no image" >&2; exit 1; }

# The config of the gateway for this proof: the upstream double of the spike
# and the decision identity of the gateway. The port of the double is the port
# of this run, so the gateway cannot talk to the double of another run.
python3 - "$spike/config.stub.example.json" "$work/config.json" "$stub_port" <<'PYEOF'
import re
import sys

source, target, port = sys.argv[1], sys.argv[2], sys.argv[3]
with open(source) as handle:
    config = handle.read()
with open(target, "w") as handle:
    handle.write(re.sub(r"127\.0\.0\.1:19090", "127.0.0.1:" + port, config))
PYEOF

STUB_PORT=$stub_port python3 "$spike/stub.py" &
stub_pid=$!
sleep 1

docker run -d --name "$container" --network host   -e APP_PORT=$gateway_port -e APP_DIR=/app/data   -v "$work:/app/data" "$image" >/dev/null

i=0
while [ "$i" -lt 90 ]; do
  if curl -fsS "http://127.0.0.1:$gateway_port/health" >/dev/null 2>&1; then break; fi
  i=$((i + 1))
  sleep 2
done
curl -fsS "http://127.0.0.1:$gateway_port/health" >/dev/null || { echo "the gateway did not become healthy" >&2; exit 1; }

for mode in early mid; do
  curl -fsS -X POST "http://127.0.0.1:$stub_port/reset" -d '{}' >/dev/null
  case $mode in
    early) decision=dec-u1; session=sess-u1 ;;
    mid)   decision=dec-u2; session=sess-u2 ;;
  esac
  python3 deploy/bifrost-bench/cancel-client.py   "http://127.0.0.1:$gateway_port/v1/chat/completions" "$decision" "$session" "$mode"   > "$work/client-$mode.json"
  # The gateway needs a moment to notice the caller and to report the
  # attempt. The proof waits for the report instead of sleeping: a report
  # that arrives late is a report, and a sleep that is too short is a proof
  # that fails without a reason.
  i=0
  while [ "$i" -lt 30 ]; do
    curl -fsS "http://127.0.0.1:$stub_port/state" > "$work/state-$mode.json"
    if python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); sys.exit(0 if d.get("usage") else 1)' "$work/state-$mode.json"; then
      break
    fi
    i=$((i + 1))
    sleep 1
  done
done

BENCH_DATE=${BENCH_DATE:-$(date -u +%F)}
export BENCH_DATE
export CANCEL_REPORT="$report"
export CANCEL_IMAGE="$image"
export CANCEL_DIGEST="$digest"
export CANCEL_WORK="$work"
python3 deploy/bifrost-bench/cancel-report.py
