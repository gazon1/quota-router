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
# Both of them are measured while the gateway serves other requests: a
# cancellation that only works on an idle gateway is not the cancellation a
# deployment sees.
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
# The number of the requests the gateway serves while the cancellation
# happens. The load runs on the second instance of the double, so the
# measurement of the cancelled attempt stays exact.
load=${CANCEL_LOAD:-2}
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
# The name of the container of the run carries the number of the process:
# two proofs of the cancellation can run at the same time without fighting
# for the same name.
container=bifrost-cancel-proof-$$
work=$(mktemp -d)
stub_pid=
load_pids=

# A port of the host that is free right now: two proofs of the
# cancellation can run at the same time without fighting for a port.
free_port() {
  python3 -c 'import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()'
}

gateway_port=${GATEWAY_PORT:-$(free_port)}
stub_port=${STUB_PORT:-$(free_port)}

cleanup() {
  status=$?
  for pid in $load_pids; do kill "$pid" 2>/dev/null || true; done
  if [ -z "${CANCEL_KEEP:-}" ]; then
    [ -n "$stub_pid" ] && kill "$stub_pid" 2>/dev/null || true
  fi
  # The container of the run goes away with the proof: a proof that leaves
  # a container behind leaves a port and a volume behind too. The
  # environment variable CANCEL_KEEP keeps it for the inspection of the run.
  if [ -z "${CANCEL_KEEP:-}" ]; then
    docker rm -f "$container" >/dev/null 2>&1 || true
    rm -rf "$work"
  fi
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

# The double is ready when its health endpoint answers: a proof that waits
# for a moment and hopes that the double is up is not a readiness check.
i=0
ready=0
while [ "$i" -lt 60 ]; do
  if curl -fsS --max-time 5 "http://127.0.0.1:$stub_port/health" >/dev/null 2>&1; then
    ready=1
    break
  fi
  i=$((i + 1))
  sleep 1
done
if [ "$ready" -ne 1 ]; then
  echo "the upstream double did not become ready on its health endpoint" >&2
  exit 1
fi

docker run -d --name "$container" --network host   -e APP_PORT=$gateway_port -e APP_DIR=/app/data   -v "$work:/app/data" "$image" >/dev/null

i=0
ready=0
while [ "$i" -lt 90 ]; do
  if curl -fsS --max-time 5 "http://127.0.0.1:$gateway_port/health" >/dev/null 2>&1; then
    ready=1
    break
  fi
  i=$((i + 1))
  sleep 2
done
if [ "$ready" -ne 1 ]; then
  echo "the gateway did not become healthy" >&2
  exit 1
fi

# The load of the run: the requests the gateway serves while the caller
# goes away. They run on the second instance of the double, so the calls of
# the cancelled attempt are counted exactly.
start_load() {
  load_pids=
  index=1
  while [ "$index" -le "$load" ]; do
    # The identity of the load is its own: the names of the case are not
    # reused here. A load that borrows the decision of the case spends the
    # decision of the case, and the case is then refused for a reason that
    # has nothing to do with the cancellation.
    load_decision="dec-ubload$index"
    load_session="sess-ubload$index"
    (
      curl -fsS --max-time 30 -X POST "http://127.0.0.1:$gateway_port/v1/chat/completions" \
        -H "content-type: application/json" \
        -H "x-qr-did: $load_decision" -H "x-qr-sid: $load_session" \
        -d '{"model":"stub-account-b/alias-name","messages":[{"role":"user","content":"ping"}]}' \
        >/dev/null 2>&1 || true
    ) &
    load_pids="$load_pids $!"
    index=$((index + 1))
  done
}

stop_load() {
  for pid in $load_pids; do wait "$pid" 2>/dev/null || true; done
  load_pids=
}

for mode in early mid; do
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/reset" -d '{}' >/dev/null
  case $mode in
    early) decision=dec-u1; session=sess-u1 ;;
    mid)   decision=dec-u2; session=sess-u2 ;;
  esac
  # The load of the case: the second instance of the double is slow, so the
  # requests are really in flight while the caller goes away.
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/control" \
    -d '{"instance":"b","mode":"timeout"}' >/dev/null
  start_load
  python3 deploy/bifrost-bench/cancel-client.py   "http://127.0.0.1:$gateway_port/v1/chat/completions" "$decision" "$session" "$mode"   > "$work/client-$mode.json"
  # The gateway needs a moment to notice the caller and to report the
  # attempt. The proof waits for the report instead of sleeping: a report
  # that arrives late is a report, and a sleep that is too short is a proof
  # that fails without a reason. A double that is not reachable for a
  # moment is a moment, and a double that never reports the attempt is a
  # failure of the proof.
  i=0
  confirmed=0
  while [ "$i" -lt 60 ]; do
    if curl -fsS --max-time 10 "http://127.0.0.1:$stub_port/state" > "$work/state-$mode.json" 2>/dev/null; then
      if python3 -c 'import json,sys
document = json.load(open(sys.argv[1]))
events = [event for event in document.get("usage") or [] if event.get("decision_id") == sys.argv[2]]
sys.exit(0 if events else 1)' "$work/state-$mode.json" "$decision"; then
        confirmed=1
        break
      fi
    fi
    i=$((i + 1))
    sleep 1
  done
  # The load ends before the state is read: the state of the double is the
  # state after the load, and the measurement of the cancelled attempt is
  # not the measurement of the load.
  stop_load
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/control" \
    -d '{"instance":"b","mode":"ok"}' >/dev/null
  if [ "$confirmed" -ne 1 ]; then
    echo "the attempt of the $mode cancellation was not reported by the gateway" >&2
    exit 1
  fi
  # The state of the double is read once more, after the load ended.
  curl -fsS --max-time 10 "http://127.0.0.1:$stub_port/state" > "$work/state-$mode.json"
done

BENCH_DATE=${BENCH_DATE:-$(date -u +%F)}
export BENCH_DATE
export CANCEL_REPORT="$report"
export CANCEL_IMAGE="$image"
export CANCEL_DIGEST="$digest"
export CANCEL_WORK="$work"
export CANCEL_LOAD="$load"
python3 deploy/bifrost-bench/cancel-report.py
