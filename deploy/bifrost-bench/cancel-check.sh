#!/bin/sh
# The proof that a cancelled request leaves no open upstream request
# (issue #181), against the published image of the gateway.
#
# The proof runs the real image by its digest with the upstream double of the
# spike (deploy/bifrost-spike/stub.py). The double records the lifecycle of
# every provider call: registered, stream opened, completed or disconnected.
# The cancellation is measured on the call of the cancelled request itself,
# not on a global counter and not on the calls of the load.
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
virtual_key=${BIFROST_VIRTUAL_KEY:-sk-bf-cancel-$$}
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
# Docker owns the published ports of the run. The old free_port() closed a
# socket before another process could take the port, so two proofs could
# choose the same number. The gateway and the double now start in a network
# of their own and Docker reports the loopback ports it actually assigned.
suffix=$$-$(date +%s)
container=bifrost-cancel-gateway-$suffix
stub_container=bifrost-cancel-stub-$suffix
network=bifrost-cancel-net-$suffix
gateway_port=
stub_port=
work=$(mktemp -d)
load_pids=
network_started=0
stub_started=0
gateway_started=0
cleaned=0
export BIFROST_VIRTUAL_KEY="$virtual_key"

cleanup() {
  status=$?
  if [ "$cleaned" -eq 1 ]; then exit "$status"; fi
  cleaned=1
  for pid in $load_pids; do kill "$pid" 2>/dev/null || true; done
  for pid in $load_pids; do wait "$pid" 2>/dev/null || true; done
  load_pids=
  # The container of the run goes away with the proof: a proof that leaves
  # a container behind leaves a port and a volume behind too. The
  # environment variable CANCEL_KEEP keeps it for the inspection of the run.
  if [ -z "${CANCEL_KEEP:-}" ]; then
    cleanup_failed=0
    if [ "$gateway_started" -eq 1 ]; then
      if ! docker rm -f "$container" >/dev/null 2>&1; then
        cleanup_failed=1
      fi
      if docker container inspect "$container" >/dev/null 2>&1; then cleanup_failed=1; fi
    fi
    if [ "$stub_started" -eq 1 ]; then
      if ! docker rm -f "$stub_container" >/dev/null 2>&1; then
        cleanup_failed=1
      fi
      if docker container inspect "$stub_container" >/dev/null 2>&1; then cleanup_failed=1; fi
    fi
    if [ "$network_started" -eq 1 ] && ! docker network rm "$network" >/dev/null 2>&1; then
      cleanup_failed=1
    fi
    if [ "$network_started" -eq 1 ] && docker network inspect "$network" >/dev/null 2>&1; then
      cleanup_failed=1
    fi
    rm -rf "$work"
    if [ -e "$work" ]; then cleanup_failed=1; fi
    if [ "$cleanup_failed" -ne 0 ] && [ "$status" -eq 0 ]; then
      echo "the cleanup of the cancellation proof failed" >&2
      status=1
    fi
  fi
  exit $status
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

[ -n "$image" ] || { echo "deploy/bifrost-image.env names no image" >&2; exit 1; }
[ -n "$virtual_key" ] || { echo "the cancellation proof needs a virtual key" >&2; exit 1; }
rm -f "$report"
case $load in
  ''|*[!0-9]*) echo "CANCEL_LOAD must be a positive integer" >&2; exit 1 ;;
esac
[ "$load" -ge 1 ] || { echo "CANCEL_LOAD must be a positive integer" >&2; exit 1; }

# The config of the gateway for this proof: the upstream double of the spike
# and the decision identity of the gateway. The port of the double is the port
# of this run, so the gateway cannot talk to the double of another run.
python3 - "$spike/config.stub.example.json" "$work/config.json" <<'PYEOF'
import json
import sys
import urllib.parse

source, target = sys.argv[1], sys.argv[2]
with open(source) as handle:
    document = json.load(handle)
document["client"]["enforce_auth_on_inference"] = True
document["governance"] = {
    "virtual_keys": [{
        "allow_all_providers": True,
        "id": "cancel-proof",
        "is_active": True,
        "name": "Cancellation proof",
        "value": "env.BIFROST_VIRTUAL_KEY",
    }]
}
document["plugins"][0]["config"]["controller_url"] = "http://upstream:8099"
document["plugins"][0]["config"]["usage_url"] = "http://upstream:8099/v1/usage"
for name, provider in document["providers"].items():
    parsed = urllib.parse.urlsplit(provider["network_config"]["base_url"])
    provider["network_config"]["base_url"] = urllib.parse.urlunsplit(
        (parsed.scheme, "upstream:8099", parsed.path, parsed.query, parsed.fragment))
    # The held load outlives the bounded cancellation proof. A timeout is not
    # evidence that the gateway served the concurrent requests, so only the
    # harness timeout of instance B is extended, not the production one.
    provider["network_config"]["default_request_timeout_in_seconds"] = 120 if name == "stub-account-b" else 30
with open(target, "w") as handle:
    json.dump(document, handle, indent=2)
PYEOF

docker network create "$network" >/dev/null
network_started=1
docker run -d --name "$stub_container" --network "$network" --network-alias upstream   -p 127.0.0.1::8099   -e STUB_PORT=8099 -e STUB_HOST=0.0.0.0   -v "$root/$spike/stub.py:/app/stub.py:ro" python:3.12-slim   python3 /app/stub.py >/dev/null
stub_started=1

published_port() {
  target=$1
  port=$2
  i=0
  while [ "$i" -lt 60 ]; do
    value=$(docker port "$target" "$port/tcp" 2>/dev/null || true)
    case $value in
      127.0.0.1:*|\[::1\]:*) printf '%s\n' "${value##*:}"; return 0 ;;
    esac
    i=$((i + 1))
    sleep 0.2
  done
  return 1
}

stub_port=$(published_port "$stub_container" 8099) || {
  echo "Docker did not publish the upstream double" >&2
  exit 1
}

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

docker run -d --name "$container" --network "$network" -p 127.0.0.1::8080   -e APP_PORT=8080 -e APP_DIR=/app/data   -e BIFROST_VIRTUAL_KEY="$virtual_key"   -v "$work:/app/data" "$image" >/dev/null
gateway_started=1
gateway_port=$(published_port "$container" 8080) || {
  echo "Docker did not publish the gateway" >&2
  exit 1
}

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
  mode=$1
  load_pids=
  index=1
  while [ "$index" -le "$load" ]; do
    # The identity of the load is its own: the names of the case are not
    # reused here. A load that borrows the decision of the case spends the
    # decision of the case, and the case is then refused for a reason that
    # has nothing to do with the cancellation.
    load_decision="dec-ubload$index"
    load_session="sess-ubload$index"
    status_file="$work/load-$mode-$index.status"
    error_file="$work/load-$mode-$index.err"
    body_file="$work/load-$mode-$index.sse"
    : > "$status_file"
    (
      if curl -fsS --max-time 180 -X POST "http://127.0.0.1:$gateway_port/v1/chat/completions" \
        -H "content-type: application/json" \
        -H "x-bf-vk: $virtual_key" \
        -H "x-qr-did: $load_decision" -H "x-qr-sid: $load_session" \
        -d '{"model":"stub-account-b/alias-name","messages":[{"role":"user","content":"ping"}],"stream":true}' \
        >"$body_file" 2>"$error_file"; then
        printf '0\n' > "$status_file"
      else
        printf '%s\n' "$?" > "$status_file"
      fi
    ) &
    load_pids="$load_pids $!"
    index=$((index + 1))
  done
}

stop_load() {
  mode=$1
  failed=0
  for pid in $load_pids; do
    if ! wait "$pid"; then
      failed=1
    fi
  done
  index=1
  while [ "$index" -le "$load" ]; do
    if [ "$(cat "$work/load-$mode-$index.status" 2>/dev/null || echo missing)" != 0 ]; then
      echo "the load request $index did not succeed" >&2
      cat "$work/load-$mode-$index.err" >&2 2>/dev/null || true
      failed=1
    fi
    index=$((index + 1))
  done
  load_pids=
  python3 - "$work" "$mode" "$load" <<'PYEOF'
import json
import os
import sys

work, mode, count = sys.argv[1], sys.argv[2], int(sys.argv[3])
results = []
for index in range(1, count + 1):
    try:
        with open(os.path.join(work, "load-%s-%d.status" % (mode, index))) as handle:
            status = int(handle.read().strip())
    except (OSError, ValueError):
        status = None
    try:
        with open(os.path.join(work, "load-%s-%d.sse" % (mode, index)), "rb") as handle:
            terminated = b"[DONE]" in handle.read()
    except OSError:
        terminated = False
    results.append({"index": index, "exit_code": status, "terminated": terminated})
with open(os.path.join(work, "load-%s.json" % mode), "w") as handle:
    json.dump(results, handle)
PYEOF
  return "$failed"
}

wait_for_load_barrier() {
  mode=$1
  i=0
  while [ "$i" -lt 60 ]; do
    if curl -fsS --max-time 10 "http://127.0.0.1:$stub_port/state" > "$work/barrier-$mode.json" 2>/dev/null; then
      if python3 -c 'import json,sys
document = json.load(open(sys.argv[1]))
load = int(sys.argv[2])
calls = [call for call in document.get("calls") or [] if call.get("instance") == "b"]
open_calls = [call for call in calls if call.get("stream_open")]
identities = {(call.get("quota_request_id"), call.get("quota_attempt")) for call in calls}
ok = (len(calls) == load and len(open_calls) == load
      and int(document.get("held") or 0) >= load
      and len(identities) == load
      and all(call.get("lifecycle") == "open" for call in open_calls))
sys.exit(0 if ok else 1)' "$work/barrier-$mode.json" "$load"; then
        return 0
      fi
    fi
    i=$((i + 1))
    sleep 1
  done
  return 1
}

wait_for_cancellation() {
  mode=$1
  decision=$2
  i=0
  while [ "$i" -lt 120 ]; do
    if curl -fsS --max-time 10 "http://127.0.0.1:$stub_port/state" > "$work/cancel-$mode.json" 2>/dev/null; then
      if python3 -c 'import json,sys
document = json.load(open(sys.argv[1]))
decision = sys.argv[2]
calls = [call for call in document.get("calls") or [] if call.get("instance") == "a"]
usage = [event for event in document.get("usage") or [] if event.get("decision_id") == decision]
admits = [entry for entry in document.get("admits") or [] if entry.get("id") == decision]
consumes = [entry for entry in document.get("consumes") or [] if entry.get("id") == decision]
ok = (len(calls) == 1 and calls[0].get("stream_opened") is True
      and calls[0].get("stream_open") is False
      and calls[0].get("stream_disconnected") is True
      and len(usage) == 1 and usage[0].get("outcome") == "CANCELLED"
      and len(admits) == 1 and len(consumes) == 1)
sys.exit(0 if ok else 1)' "$work/cancel-$mode.json" "$decision"; then
        return 0
      fi
    fi
    i=$((i + 1))
    sleep 0.5
  done
  return 1
}

for mode in early mid; do
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/reset" -d '{}' >/dev/null
  case $mode in
    early) decision=dec-u1; session=sess-u1 ;;
    mid)   decision=dec-u2; session=sess-u2 ;;
  esac
  # The load of the case streams to instance B and is held after its first
  # event. The cancellation cannot start until every load stream is open at
  # the provider barrier.
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/control" \
    -d '{"instance":"b","mode":"hold","after":1}' >/dev/null
  start_load "$mode"
  if ! wait_for_load_barrier "$mode"; then
    echo "the load did not open every provider stream at the barrier" >&2
    exit 1
  fi
  python3 deploy/bifrost-bench/cancel-client.py   "http://127.0.0.1:$gateway_port/v1/chat/completions" "$decision" "$session" "$mode"   > "$work/client-$mode.json"
  # The cancelled request is confirmed by its own provider lifecycle and its
  # own usage event before the load barrier is released.
  if ! wait_for_cancellation "$mode" "$decision"; then
    echo "the $mode cancellation was not confirmed while the load was held" >&2
    exit 1
  fi
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/release" -d '{}' >/dev/null
  if ! stop_load "$mode"; then
    echo "the load of the $mode cancellation failed" >&2
    exit 1
  fi
  curl -fsS --max-time 10 -X POST "http://127.0.0.1:$stub_port/control" \
    -d '{"instance":"b","mode":"ok"}' >/dev/null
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
