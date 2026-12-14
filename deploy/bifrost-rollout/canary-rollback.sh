#!/bin/sh
# The demonstration of the canary and of the rollback of the Bifrost gateway
# (issue #182).
#
# The script brings the deployment up with the production overlay, sends one
# managed request through the gateway and takes the gateway away again. It
# proves three things that a file cannot prove:
#
#   1. the overlay really starts: the gateway comes up next to the Controller
#      and answers with its virtual key, and refuses without it;
#   2. the managed path works: the gateway asks the Controller for one
#      decision, the attempt is reported once, and the spool of the usage
#      events drains;
#   3. the rollback is cheap: stopping the gateway returns the traffic to
#      LiteLLM and leaves the Controller and the data untouched.
#
# The credentials come from the environment and from deploy/.env. Nothing is
# written into the report: only the statuses, the counts and the digests.
#
# Usage:
#   COMMANDCODE_API_KEY=... sh deploy/bifrost-rollout/canary-rollback.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The HTTP logic of the repository lives in Python: the client of the
# requests is HTTPX and the libraries of the proofs live in the locked
# environment of the proofs. The environment of the repository is used when
# it is there, and the Python of the machine otherwise.
PYTHON=${PYTHON:-}
if [ -z "$PYTHON" ]; then
  if [ -x "$root/deploy/bifrost_proofs/.venv/bin/python" ]; then
    PYTHON="$root/deploy/bifrost_proofs/.venv/bin/python"
  else
    PYTHON=python3
  fi
fi
PROBE="$root/deploy/bifrost_proofs/http_probe.py"

report=docs/fixtures/bifrost/canary-rollback-report.json
# The compose project of the demonstration is unique: two runs on one host
# must not fight over the same containers and the same volume, and the
# cleanup of one run must not remove the data of another run.
project="quota-router-canary-$$-$(date +%s)"
# The volume of the gateway. The spool of the usage events lives on it, so
# the rollback must not take the data of the gateway away with it.
volume="${project}_bifrost-data"
# The host ports of the demonstration. The gateway keeps the port of the
# overlay (127.0.0.1:8081); the Controller and LiteLLM move to other ports,
# because the ports of the deployment are often taken by other services of
# the host.
controller_port=${CONTROLLER_PORT:-18080}
litellm_port=${LITELLM_PORT:-14000}
alias=free-coding
virtual_key=${BIFROST_VIRTUAL_KEY:-sk-bf-canary-0000000000000000000000000}
# The overlay reads the virtual key from the environment of the compose, so
# the value of the demonstration is exported: a gateway without a virtual key
# refuses every request, and a refusal of an unauthenticated request must not
# look like a refusal of an authenticated one.
export BIFROST_VIRTUAL_KEY="$virtual_key"
# The overlay reads the key of the provider instance from the environment. One
# instance is one account and one key: the key of the demonstration is the
# key of the account A.
export COMMANDCODE_API_KEY_A="${COMMANDCODE_API_KEY_A:-$COMMANDCODE_API_KEY}"
work=$(mktemp -d)
override="$work/demo.yaml"

# The image of the gateway of the demonstration. It is the pinned digest of
# the record, or the image the caller names: the report names the image that
# ran, so a demonstration against a local build is never presented as a
# demonstration of the published artifact.
bifrost_image=$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)
if [ -n "${CANARY_BIFROST_IMAGE:-}" ]; then bifrost_image=$CANARY_BIFROST_IMAGE; fi

cleanup() {
  docker compose -p "$project" -f deploy/compose.yaml -f deploy/compose.bifrost.override.yaml -f "$override" down -v >/dev/null 2>&1 || true
}
trap cleanup EXIT

if [ -z "${COMMANDCODE_API_KEY:-}" ]; then
  echo "COMMANDCODE_API_KEY is not set: the demonstration cannot run" >&2
  exit 1
fi
if [ ! -f deploy/.env ]; then
  echo "deploy/.env is missing: copy deploy/.env.example and fill the keys" >&2
  exit 1
fi

# The demonstration runs the real overlay. The only thing it adds is another
# host port for the Controller and LiteLLM, and the canonical catalogue as
# the configuration of the Controller, so that the decision of the managed
# path comes from the same source as the configuration of the gateway.
cat > "$override" <<EOF
services:
  bifrost:
    image: $bifrost_image
  quota-controller:
    ports: !override
      - "127.0.0.1:$controller_port:8080"
    volumes:
      - ./bifrost-config.source.yaml:/etc/quota-router/config.yaml:ro
    environment:
      QUOTA_ROUTER_CONFIG_FILE: /etc/quota-router/config.yaml
      QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY: "${COMMANDCODE_API_KEY:-}"
  litellm:
    ports: !override
      - "127.0.0.1:$litellm_port:4000"
EOF

compose() {
  docker compose -p "$project" -f deploy/compose.yaml -f deploy/compose.bifrost.override.yaml -f "$override" "$@"
}

wait_for() {
  # The wait is the one of the proofs: a bounded wait of HTTPX that never
  # guesses the state of the endpoint.
  "$PYTHON" "$PROBE" wait "$1" --timeout 180
}

# ask_decision asks the Controller for one decision of the alias and returns
# its identity. The answer of the Controller is not stored: only the identity
# of the decision is used.
ask_decision() {
  session=$1
  payload=$(printf '{"version":1,"session_id":"%s","capabilities":{},"override":{"model_alias":"%s"}}' "$session" "$alias")
  "$PYTHON" "$PROBE" get "$controller/v1/routing/select"   --method POST --header "authorization: Bearer $token" --header 'content-type: application/json'   --data "$payload"   | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("decision") or d).get("decision_id",""))'
}

echo "bringing the deployment up with the overlay"
# The Controller is built from the source of this repository: an image that is
# older than the source is a Controller that does not know the catalogue.
compose build quota-controller >/dev/null
compose up -d >/dev/null

controller="http://127.0.0.1:$controller_port"
gateway="http://127.0.0.1:8081"
litellm="http://127.0.0.1:$litellm_port"
token=$(sed -n 's/^QUOTA_ROUTER_AUTH__TOKEN=//p' deploy/.env | head -1)
master_key=$(sed -n 's/^LITELLM_MASTER_KEY=//p' deploy/.env | head -1)

wait_for "$controller/health" || { echo "the controller did not become healthy" >&2; exit 1; }
wait_for "$gateway/health" || { echo "the gateway did not become healthy" >&2; exit 1; }
wait_for "$litellm/health/liveliness" || { echo "the litellm baseline did not become healthy" >&2; exit 1; }

# The spool of the usage events: the backlog is the health of the usage path.
# The contract of the state is the aggregated one: a backlog, a dead letter
# and an error of the file system of the spool all make the usage path
# unhealthy, and a single counter would hide the two of them.
spool_state() {
  compose exec -T bifrost cat /app/data/usage-outbox/status.json 2>/dev/null || echo '{}'
}
# The marker of a failed write of the state. Its presence means the file on
# the disk is the state of an earlier moment, and a state that cannot be
# refreshed is not evidence of a healthy spool.
spool_marker() {
  if compose exec -T bifrost test -e /app/data/usage-outbox/status.json.failed >/dev/null 2>&1; then
    echo 1
  else
    echo 0
  fi
}
# The health of the gateway as Docker sees it. The health check of the
# container reads the state of the spool, so a gateway whose accounting is
# broken is unhealthy even when it answers its own health endpoint.
gateway_health() {
  container=$(compose ps -q bifrost 2>/dev/null | head -1)
  if [ -z "$container" ]; then
    echo unknown
    return
  fi
  docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$container" 2>/dev/null || echo unknown
}
wait_for_gateway_health() {
  i=0
  while [ "$i" -lt 30 ]; do
    if [ "$(gateway_health)" = "healthy" ]; then return 0; fi
    i=$((i + 1))
    sleep 2
  done
  return 1
}
spool_healthy() {
  spool_state | grep -q '"healthy":true'
}
wait_for_spool() {
  i=0
  while [ "$i" -lt 30 ]; do
    if spool_healthy; then return 0; fi
    i=$((i + 1))
    sleep 2
  done
  return 1
}
wait_for_spool || echo "the spool of the usage events is not healthy before the canary" >&2

echo "the canary: one managed request through the gateway"
# The decisions of the Controller, the way the Codex Router hook asks for it.
# Every request gets its own decision: a decision is consumed once, so the
# refused request and the served request cannot share one.
decision_id=$(ask_decision canary-managed)
unauth_decision_id=$(ask_decision canary-unauthenticated)
rollback_decision_id=$(ask_decision canary-rollback)
if [ -z "$decision_id" ] || [ -z "$unauth_decision_id" ] || [ -z "$rollback_decision_id" ]; then
  echo "the controller did not answer a decision" >&2
  exit 1
fi

# Without the virtual key the inference endpoint is closed.
unauthenticated=$("$PYTHON" "$PROBE" get "$gateway/v1/chat/completions"   --method POST --header 'content-type: application/json' --header "x-qr-did: $unauth_decision_id" --header "x-qr-sid: canary-unauthenticated"   --data '{"model":"stealth/glyph-cluster:free","messages":[{"role":"user","content":"ping"}]}'   --status --out /dev/null --timeout 120)

# With the virtual key the request is served. The provider may refuse it (the
# free tier of CommandCode rate-limits), and a refusal is recorded as a
# refusal of the provider, not as a fault of the gateway.
managed=$("$PYTHON" "$PROBE" get "$gateway/v1/chat/completions"   --method POST --header 'content-type: application/json' --header "x-bf-vk: $virtual_key"   --header "x-qr-did: $decision_id" --header 'x-qr-sid: canary-managed'   --data '{"model":"stealth/glyph-cluster:free","messages":[{"role":"user","content":"ping"}]}'   --status --out "$work/managed.json" --timeout 120)
# The refusal of the provider and the refusal of the gateway look alike from
# the outside, so the body of the answer decides which one it was. Only the
# class of the answer is kept: the text of the provider stays out of the
# report.
outcome=$(python3 -c '
import json, sys
status, path = int(sys.argv[1]), sys.argv[2]
try:
    with open(path) as handle:
        body = json.load(handle)
except Exception:
    body = {}
if 200 <= status < 300:
    kind = "served"
else:
    kind = str((body.get("error") or {}).get("type") or "")
if kind == "quota_decision_rejected":
    kind = "rejected_by_the_gateway"
elif kind == "rate_limit_error":
    kind = "refused_by_the_provider"
print(kind)' "$managed" "$work/managed.json")

# The spool drains: the usage event of the attempt reaches the Controller.
wait_for_spool || echo "the spool of the usage events did not drain" >&2
wait_for_gateway_health || echo "the Docker health check of the gateway did not become healthy" >&2
spool=$(spool_state)
marker=$(spool_marker)
health=$(gateway_health)
usage=$("$PYTHON" "$PROBE" get "$controller/v1/usage" --header "authorization: Bearer $token" 2>/dev/null || echo '{}')
usage_rows=$(printf '%s' "$usage" | python3 -c '
import json,sys
try:
    d=json.load(sys.stdin)
except Exception:
    d=[]
if isinstance(d,dict):
    d=d.get("usage",d.get("records",[]))
print(len(d or []))')
# The rows of the canary itself: the check is about the decision of the
# canary and not about the number of the rows of the Controller, which
# carries the rows of every request of the deployment.
usage_for_decision=$(printf '%s' "$usage" | python3 deploy/bifrost-rollout/usage-rows.py "$decision_id")

echo "the rollback: the gateway goes away, LiteLLM takes the traffic"
# The state of the volume before the rollback: the files of the spool and the
# records among them. The rollback is proved by the volume itself, so the
# state of the volume is recorded before the gateway is stopped and read
# again after it.
#
# The volume probe proves that the volume itself keeps a file across the stop.
# It is separate from the outbox record below: a plain file does not prove
# that the gateway's durable accounting survives.
probe=0
if compose exec -T bifrost sh -c 'printf canary > /app/data/usage-outbox/canary-probe.json' >/dev/null 2>&1; then
  probe=1
fi

# The rollback proof is a real armed reservation created by the production Go
# writer. The probe binary imports the same quota_decision package as the
# gateway; there is no second Python implementation of the outbox format.
recovery_request_id="canary-outbox-recovery-$project"
recovery_decision_id="canary-outbox-recovery-$project"
recovery_attempt_id="canary-outbox-recovery-attempt-$project"
probe_bin="$work/outbox-probe"
gateway_arch=$(docker image inspect --format '{{.Architecture}}' "$bifrost_image" 2>/dev/null || uname -m)
case "$gateway_arch" in
  amd64|x86_64) probe_arch=amd64 ;;
  arm64|aarch64) probe_arch=arm64 ;;
  *) echo "unsupported gateway architecture for the outbox probe: $gateway_arch" >&2; exit 1 ;;
esac
(cd deploy/bifrost-spike/embedded && GOTOOLCHAIN=go1.27.5 CGO_ENABLED=0 GOOS=linux GOARCH="$probe_arch" go build -trimpath -o "$probe_bin" ./cmd/outbox-probe) >/dev/null
record_name=""
record_before='{}'
record_created=0
if container=$(compose ps -q bifrost 2>/dev/null | head -1) && [ -n "$container" ] && \
  docker cp "$probe_bin" "$container:/app/data/outbox-probe" >/dev/null 2>&1 && \
  record_name=$(compose exec -T bifrost /app/data/outbox-probe \
    --dir /app/data/usage-outbox \
    --request-id "$recovery_request_id" \
    --attempt-id "$recovery_attempt_id" \
    --decision-id "$recovery_decision_id"); then
  record_created=1
  docker cp "$container:/app/data/usage-outbox/$record_name" "$work/outbox-record-before.json" >/dev/null 2>&1
  record_before=$(python3 deploy/bifrost-rollout/outbox-record.py inspect --name "$record_name" "$work/outbox-record-before.json")
  compose exec -T bifrost rm -f /app/data/outbox-probe >/dev/null 2>&1 || true
fi
volume_before=$(docker run --rm -v "$volume:/data" alpine:3 sh -c 'ls /data/usage-outbox 2>/dev/null | sort' 2>/dev/null || echo "")
# The records of the spool: the events, the dead letters, the reservations
# and the quarantined files. The state file of the spool is not among them.
records_before=$(docker run --rm -v "$volume:/data" alpine:3 sh -c 'ls /data/usage-outbox 2>/dev/null | grep -E "^(event|dead|resv|corrupt)-" | sort' 2>/dev/null || echo "")
compose stop bifrost >/dev/null
gateway_after=$("$PYTHON" "$PROBE" get "$gateway/health" --status --out /dev/null --timeout 5)
litellm_after=$("$PYTHON" "$PROBE" get "$litellm/health/liveliness" --status --out /dev/null --timeout 10)
# The LiteLLM baseline answers the request of the alias on its own. The
# provider may refuse it; what matters is that the proxy answers.
#
# The baseline is configured with the alias slice plugin: it fails closed
# without the metadata of a decision of the Controller, so a request without
# the metadata is answered with a proxy error ("no deployments left after
# routing-plugin filtering"). Such an answer proves nothing about the
# baseline, so the request carries the metadata of a decision of its own and
# reaches the provider the way the traffic of the deployment reaches it.
litellm_request=$("$PYTHON" "$PROBE" get "$litellm/v1/chat/completions"   --method POST --header 'content-type: application/json' --header "authorization: Bearer $master_key"   --data '{"model":"'"$alias"'","messages":[{"role":"user","content":"ping"}],"metadata":{"decision_id":"'"$rollback_decision_id"'","session_id":"canary-rollback"}}'   --status --out "$work/litellm.json" --timeout 60)
# The outcome of the baseline is classified the way the outcome of the
# managed request is: a served answer, a refusal of the provider or a fault
# of the deployment. Only the class of the answer is kept.
litellm_outcome=$(python3 -c '
import json, sys
status, path = int(sys.argv[1]), sys.argv[2]
try:
    with open(path) as handle:
        body = json.load(handle)
except Exception:
    body = {}
if 200 <= status < 300:
    kind = "served"
else:
    error = body.get("error") or {}
    kind = str(error.get("type") or "")
    message = str(error.get("message") or "")
if kind == "rate_limit_error" or status == 429:
    kind = "refused_by_the_provider"
elif kind == "quota_decision_rejected":
    kind = "rejected_by_the_gateway"
elif "routing-plugin filtering" in message:
    # The refusal of the routing contract of the baseline: the alias slice
    # plugin (issue #146) only lets a request through with a published
    # decision whose deployment names the deployment of LiteLLM. The
    # catalogue of a Bifrost deployment names the instance of the gateway
    # instead, so the baseline refuses the alias request by its own contract.
    # That is a refusal of the deployment, not a fault of the proxy, and it
    # is told apart from a fault of the proxy by the message of LiteLLM.
    kind = "refused_by_the_routing_contract"
elif not kind:
    kind = "unknown"
print(kind)' "$litellm_request" "$work/litellm.json")
controller_after=$("$PYTHON" "$PROBE" get "$controller/health" --status --out /dev/null --timeout 10)
# The data of the gateway survives the rollback: the volume keeps its content
# and its records after the gateway is gone.
volume_after=$(docker run --rm -v "$volume:/data" alpine:3 sh -c 'ls /data/usage-outbox 2>/dev/null | sort' 2>/dev/null || echo "")
records_after=$(docker run --rm -v "$volume:/data" alpine:3 sh -c 'ls /data/usage-outbox 2>/dev/null | grep -E "^(event|dead|resv|corrupt)-" | sort' 2>/dev/null || echo "")
record_after='{}'
if docker run --rm -v "$volume:/data" alpine:3 sh -c "cat /data/usage-outbox/$record_name" > "$work/outbox-record-after.json" 2>/dev/null; then
  record_after=$(python3 deploy/bifrost-rollout/outbox-record.py inspect --name "$record_name" "$work/outbox-record-after.json")
fi
volume_files=$(printf '%s\n' "$volume_after" | grep -c . || true)
# The probe of the rollback: it is on the volume after the gateway is gone.
probe_after=0
if docker run --rm -v "$volume:/data" alpine:3 sh -c 'test -f /data/usage-outbox/canary-probe.json' >/dev/null 2>&1; then
  probe_after=1
fi

# Reopen the gateway on the same volume. Recovery must turn the armed
# reservation into exactly one usage event, which the Controller records under
# the identity of the recovery decision. This is the proof that the surviving
# record is not merely bytes on a volume.
echo "the reopen: the recovered outbox record reaches the Controller"
compose up -d bifrost >/dev/null
wait_for "$gateway/health" || echo "the gateway did not restart after the rollback" >&2
recovered=0
recovered_spool='{}'
recovered_usage='{"rows":0,"attempts":[],"outcomes":[]}'
i=0
while [ "$i" -lt 60 ]; do
  usage=$("$PYTHON" "$PROBE" get "$controller/v1/usage" --header "authorization: Bearer $token" 2>/dev/null || echo '{}')
  recovered_usage=$(printf '%s' "$usage" | python3 deploy/bifrost-rollout/usage-rows.py "$recovery_decision_id")
  if printf '%s' "$recovered_usage" | grep -q '"rows": 1'; then
    recovered=1
    break
  fi
  i=$((i + 1))
  sleep 2
done
if [ "$recovered" -eq 1 ]; then
  i=0
  while [ "$i" -lt 30 ]; do
    recovered_spool=$(spool_state)
    if printf '%s' "$recovered_spool" | grep -q '"healthy":true'; then break; fi
    i=$((i + 1))
    sleep 2
  done
fi
compose stop bifrost >/dev/null 2>&1 || true

digest=$(sed -n 's/^BIFROST_DIGEST=//p' deploy/bifrost-image.env)
if [ -n "${CANARY_BIFROST_IMAGE:-}" ]; then digest=""; fi

export BENCH_DATE="${BENCH_DATE:-$(date -u +%F)}"
export CANARY_REPORT="$report"
export CANARY_IMAGE="$bifrost_image"
export CANARY_DIGEST="$digest"
export CANARY_DECISION_ID="$decision_id"
export CANARY_UNAUTHENTICATED="$unauthenticated"
export CANARY_MANAGED="$managed"
export CANARY_OUTCOME="$outcome"
export CANARY_SPOOL="$spool"
export CANARY_SPOOL_MARKER="$marker"
export CANARY_GATEWAY_HEALTH="$health"
export CANARY_USAGE_ROWS="$usage_rows"
export CANARY_USAGE_FOR_DECISION="$usage_for_decision"
export CANARY_GATEWAY_AFTER="$gateway_after"
export CANARY_LITELLM_AFTER="$litellm_after"
export CANARY_LITELLM_REQUEST="$litellm_request"
export CANARY_LITELLM_OUTCOME="$litellm_outcome"
export CANARY_CONTROLLER_AFTER="$controller_after"
export CANARY_VOLUME_FILES="$volume_files"
export CANARY_VOLUME_PROBE="$probe"
export CANARY_VOLUME_PROBE_AFTER="$probe_after"
export CANARY_VOLUME_BEFORE="$volume_before"
export CANARY_VOLUME_AFTER="$volume_after"
export CANARY_VOLUME_RECORDS_BEFORE="$records_before"
export CANARY_VOLUME_RECORDS_AFTER="$records_after"
export CANARY_OUTBOX_RECORD_NAME="$record_name"
export CANARY_OUTBOX_RECORD_CREATED="$record_created"
export CANARY_OUTBOX_RECORD_BEFORE="$record_before"
export CANARY_OUTBOX_RECORD_AFTER="$record_after"
export CANARY_OUTBOX_RECOVERED="$recovered"
export CANARY_RECOVERED_SPOOL="$recovered_spool"
export CANARY_RECOVERED_USAGE_FOR_DECISION="$recovered_usage"
# The report is the verdict: a condition that does not hold fails the report
# and the demonstration ends with a non-zero exit code.
python3 deploy/bifrost-rollout/report.py
