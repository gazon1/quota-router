#!/bin/sh
# The reproducible comparison of the two gateways (issue #181).
#
# The same workload is sent to the Bifrost gateway and to the LiteLLM
# baseline, with the same provider, the same model and the same credentials.
# The credentials are read from the environment and are never written to a
# file, a report or a log line.
#
# The run writes docs/fixtures/bifrost/benchmark-report.json. A run without
# credentials or with a rate-limited provider is recorded as blocked, not as a
# pass: a benchmark that did not measure anything proves nothing.
#
# Usage:
#   COMMANDCODE_API_KEY=... sh deploy/bifrost-bench/run-bench.sh
#
# The model of the run is an environment variable, so the same harness
# measures the free tier and a paid model without a second implementation:
#
#   BENCH_MODEL             the model the clients ask for (the catalogue id)
#   BENCH_ALIAS             the routing alias of that model
#   BENCH_GATEWAY_MODEL     the model name the gateway sends upstream
#   BENCH_UPSTREAM_MODEL    the LiteLLM model of the baseline
#   BENCH_API_BASE          the base URL of the provider
#   BENCH_CONFIG_SOURCE     the canonical configuration of the run
#   BENCH_REPORT            the report the run writes
#
# A paid model is a decision of the operator, not of the harness: the
# workload is the same either way, and the report names the model it measured.
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The bench is Python: the client of the requests is HTTPX and the
# libraries of the proofs live in the locked environment of the proofs. The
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
PROBE="$root/deploy/bifrost_proofs/http_probe.py"

report=${BENCH_REPORT:-docs/fixtures/bifrost/benchmark-report.json}
work=$(mktemp -d)
# The date of the run is part of the report: a measurement without a date is
# not a measurement of anything.
BENCH_DATE=${BENCH_DATE:-$(date -u +%F)}
export BENCH_DATE
controller_port=18080
# The gateways are published on the loopback of the host: the port of the
# host is not the port of the container, so a service that already uses a
# port on the host does not collide with the measurement.
bifrost_port=18481
litellm_port=18482
token=bench-token
# The virtual key of the Bifrost gateway. The value must carry the prefix
# Bifrost uses for its own keys: a value without it is not a virtual key, and
# the gateway replaces it with a generated one.
virtual_key=sk-bf-bench-0000000000000000000000000000

cleanup() {
  docker rm -f bench-bifrost bench-litellm >/dev/null 2>&1 || true
  if [ -n "${controller_pid:-}" ]; then kill "$controller_pid" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

# The pinned artifacts. The Bifrost image is the published digest; the
# LiteLLM baseline is the digest the production deployment pins.
bifrost_image=$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env 2>/dev/null || true)
# A local build of the same source can be measured without a publication.
# The report names the image that was measured either way, so a run against
# a local build is never presented as a run against the published artifact.
if [ -n "${BIFROST_BENCH_IMAGE:-}" ]; then bifrost_image=$BIFROST_BENCH_IMAGE; fi
litellm_image=$(sed -n 's/^.*image: \(ghcr.io\/berriai\/litellm[^ ]*\).*/\1/p' deploy/compose.yaml | head -1)
model=${BENCH_MODEL:-commandcode/stealth/glyph-cluster:free}
alias=${BENCH_ALIAS:-free-coding}
gateway_model=${BENCH_GATEWAY_MODEL:-stealth/glyph-cluster:free}
upstream_model=${BENCH_UPSTREAM_MODEL:-openai/stealth/glyph-cluster:free}
api_base=${BENCH_API_BASE:-https://api.commandcode.ai/provider/v1}
config_source=${BENCH_CONFIG_SOURCE:-deploy/bifrost-config.source.yaml}

key=${COMMANDCODE_API_KEY:-}
if [ -z "$key" ]; then
  mkdir -p "$(dirname "$report")"
  cat > "$report" <<EOF
{
  "issue": 181,
  "date": "$(date -u +%F)",
  "status": "blocked",
  "reason": "no provider credential in the environment (COMMANDCODE_API_KEY); an unavailable credential is a blocked benchmark, not a pass",
  "verdict": "NO-GO",
  "content_policy": "No prompt, provider response or credential is stored."
}
EOF
  echo "no credential: the benchmark is blocked" >&2
  exit 0
fi

echo "building the controller and the gateway configuration"
GOTOOLCHAIN=go1.27.5 go build -o "$work/quota-controller" ./cmd/quota-controller
GOTOOLCHAIN=go1.27.5 go run ./cmd/bifrost-config \
  --config "$config_source" \
  --out "$work/bifrost.json" \
  --controller-url "http://host.docker.internal:$controller_port" \
  --usage-url "http://host.docker.internal:$controller_port/v1/usage" >/dev/null

cat > "$work/litellm.yaml" <<EOF
model_list:
  - model_name: $model
    litellm_params:
      model: $upstream_model
      api_base: $api_base
      api_key: os.environ/COMMAND_CODE_API_KEY
  - model_name: $alias
    litellm_params:
      model: $upstream_model
      api_base: $api_base
      api_key: os.environ/COMMAND_CODE_API_KEY
router_settings:
  disable_cooldowns: true
  num_retries: 0
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
EOF

echo "starting the controller"
QUOTA_ROUTER_CONFIG_FILE="$config_source" \
QUOTA_ROUTER_SERVER__ADDR=":$controller_port" \
QUOTA_ROUTER_AUTH__TOKEN="$token" \
QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY="$key" \
QUOTA_ROUTER_SQLITE__PATH="$work/bench.db" \
"$work/quota-controller" >"$work/controller.log" 2>&1 &
controller_pid=$!

echo "starting the gateways"
docker rm -f bench-bifrost bench-litellm >/dev/null 2>&1 || true
docker run -d --name bench-bifrost \
  --add-host host.docker.internal:host-gateway \
  -p "127.0.0.1:$bifrost_port:8080" \
  -v "$work/bifrost.json:/app/data/config.json:ro" \
  -e QUOTA_ROUTER_TOKEN="$token" \
  -e COMMANDCODE_API_KEY_A="$key" \
  -e BIFROST_VIRTUAL_KEY="$virtual_key" \
  "$bifrost_image" >/dev/null
docker run -d --name bench-litellm \
  -p "127.0.0.1:$litellm_port:4000" \
  -v "$work/litellm.yaml:/app/config.yaml:ro" \
  -e COMMAND_CODE_API_KEY="$key" \
  -e LITELLM_MASTER_KEY="$virtual_key" \
  "$litellm_image" --config /app/config.yaml >/dev/null

wait_for() {
  "$PYTHON" "$PROBE" wait "$1" --timeout 180
}
wait_for "http://127.0.0.1:$bifrost_port/health" || { echo "the bifrost gateway did not become healthy" >&2; exit 1; }
wait_for "http://127.0.0.1:$litellm_port/health/liveliness" || { echo "the litellm baseline did not become healthy" >&2; exit 1; }

# The resource sampler: the memory and the CPU of both containers while the
# workload runs.
sampler() {
  while true; do
    docker stats --no-stream --format '{{.Name}} {{.MemUsage}} {{.CPUPerc}}' bench-bifrost bench-litellm 2>/dev/null >>"$work/stats.txt" || true
    sleep 2
  done
}
sampler &
sampler_pid=$!

runs=""
run_case() {
  label=$1
  url=$2
  model_name=$3
  controller=$4
  requests=$5
  concurrency=$6
  mode=$7
  stream=$8
  out="$work/case-$label.json"
  # The Bifrost gateway authenticates with its virtual key in its own header,
  # the LiteLLM baseline with its master key in the authorization header.
  # Each gateway is measured with the credential it really uses.
  auth=$9
  set -- --url "$url" --model "$model_name" --label "$label" --requests "$requests" \
    --concurrency "$concurrency" --mode "$mode" --timeout 120 --out "$out"
  if [ "$auth" = "virtual" ]; then set -- "$@" --virtual-key "$virtual_key"; fi
  if [ "$auth" = "master" ]; then set -- "$@" --api-key "$virtual_key"; fi
  if [ -n "$controller" ]; then set -- "$@" --controller "$controller" --token "$token" --alias "$alias"; fi
  if [ "$stream" = "yes" ]; then set -- "$@" --stream; fi
  "$PYTHON" deploy/bifrost-bench/bench.py "$@" >/dev/null
  runs="$runs $out"
  echo "$label: $("$PYTHON" -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["requests"], "requests", d["ok"], "ok", d["errors"], "errors", d["p95_ms"], "ms p95")' "$out")"
}

# The single-shot cases run before the load: the free tier of the provider
# refuses requests when the quota of the minute is spent, and a refused case
# measures the refusal and not the gateway.
# A stream that is consumed only in part.
run_case "bifrost-partial" "http://127.0.0.1:$bifrost_port/v1/chat/completions" \
  "$gateway_model" "http://127.0.0.1:$controller_port" 1 1 partial yes virtual
# A stream the client cancels.
run_case "bifrost-cancel" "http://127.0.0.1:$bifrost_port/v1/chat/completions" \
  "$gateway_model" "http://127.0.0.1:$controller_port" 1 1 cancel yes virtual

for concurrency in 1 10 50; do
  case "$concurrency" in
    1) requests=3 ;;
    10) requests=1 ;;
    *) requests=1 ;;
  esac
  run_case "bifrost-nonstream-$concurrency" "http://127.0.0.1:$bifrost_port/v1/chat/completions" \
    "$gateway_model" "http://127.0.0.1:$controller_port" "$requests" "$concurrency" full no virtual
  run_case "litellm-nonstream-$concurrency" "http://127.0.0.1:$litellm_port/v1/chat/completions" \
    "$model" "" "$requests" "$concurrency" full no master
  run_case "bifrost-stream-$concurrency" "http://127.0.0.1:$bifrost_port/v1/chat/completions" \
    "$gateway_model" "http://127.0.0.1:$controller_port" "$requests" "$concurrency" full yes virtual
  run_case "litellm-stream-$concurrency" "http://127.0.0.1:$litellm_port/v1/chat/completions" \
    "$model" "" "$requests" "$concurrency" full yes master
done

kill "$sampler_pid" >/dev/null 2>&1 || true

# The graceful shutdown: a stream is in flight and the gateway is stopped.
# The free tier of the provider refuses requests from time to time, and a
# refused request proves nothing about the drain: the case is tried again
# until the provider actually serves the stream.
graceful_ok=false
attempt=0
while [ "$attempt" -lt 3 ]; do
  attempt=$((attempt + 1))
  python3 deploy/bifrost-bench/bench.py --url "http://127.0.0.1:$bifrost_port/v1/chat/completions" \
    --model "$gateway_model" --label graceful --requests 1 --concurrency 1 --stream --timeout 120 \
    --controller "http://127.0.0.1:$controller_port" --token "$token" --alias "$alias" \
    --virtual-key "$virtual_key" >"$work/graceful.json" 2>&1 &
  graceful_pid=$!
  sleep 5
  docker stop --time 60 bench-bifrost >/dev/null
  wait "$graceful_pid" >/dev/null 2>&1 || true
  if grep -q '"ok": 1' "$work/graceful.json" 2>/dev/null; then graceful_ok=true; break; fi
  # The gateway was stopped to prove the drain; it is brought back for the
  # next attempt.
  docker start bench-bifrost >/dev/null
  wait_for "http://127.0.0.1:$bifrost_port/health" || break
done
BENCH_GRACEFUL_ATTEMPTS=$attempt
export BENCH_GRACEFUL_ATTEMPTS
# The exit code of the container: a gateway that is killed while it drains a
# stream has not drained it.
exit_code=$(docker inspect bench-bifrost --format '{{.State.ExitCode}}' 2>/dev/null || echo "")
oom_killed=$(docker inspect bench-bifrost --format '{{.State.OOMKilled}}' 2>/dev/null || echo "")

# The usage rows of the Controller: the cancellation and the single writer.
# The query asks for the whole history of the run: the default limit of the
# endpoint is smaller than the workload, and a truncated answer would read
# as fewer accounted attempts than the run made.
usage=$("$PYTHON" "$PROBE" get "http://127.0.0.1:$controller_port/v1/usage?limit=1000" --header "authorization: Bearer $token" 2>/dev/null || echo '{}')

"$PYTHON" - "$work" "$report" "$bifrost_image" "$litellm_image" "$model" "$graceful_ok" "$usage" "$exit_code" "$oom_killed" "$alias" "$upstream_model" "$api_base" "$config_source" <<'PYEOF'
import glob
import json
import os
import sys

(
    work, report, bifrost_image, litellm_image, model, graceful_ok, usage, exit_code, oom_killed,
    alias, upstream_model, api_base, config_source,
) = sys.argv[1:14]
cases = []
for path in sorted(glob.glob(os.path.join(work, "case-*.json"))):
    with open(path) as handle:
        cases.append(json.load(handle))

resources = {}
stats = os.path.join(work, "stats.txt")
if os.path.exists(stats):
    for line in open(stats):
        # The line is "<name> <used> / <limit> <cpu>": the memory carries a
        # space of its own.
        parts = line.split()
        if len(parts) < 4:
            continue
        name = parts[0]
        used = parts[1]
        cpu = parts[-1]
        number = float("".join(c for c in used if c.isdigit() or c == ".") or 0)
        percent = float("".join(c for c in cpu if c.isdigit() or c == ".") or 0)
        entry = resources.setdefault(name, {"max_memory": "", "max_cpu_percent": 0})
        if not entry["max_memory"] or number > float(
            "".join(c for c in entry["max_memory"] if c.isdigit() or c == ".") or 0
        ):
            entry["max_memory"] = used
        if percent > entry["max_cpu_percent"]:
            entry["max_cpu_percent"] = percent

outcomes = {}
try:
    rows = json.loads(usage)
    if isinstance(rows, dict):
        rows = rows.get("usage", rows.get("records", []))
    for row in rows or []:
        outcome = row.get("outcome", "unknown")
        outcomes[outcome] = outcomes.get(outcome, 0) + 1
except Exception:
    pass

# Whether the provider was there: a case in which the provider refused every
# request measures the refusal and not the gateway.
for case in cases:
    statuses = case.get("statuses") or {}
    case["provider_available"] = "200" in statuses

refused = [c["label"] for c in cases if not c["provider_available"]]
# A refusal of the provider is not a fault of the gateway: the free tier of
# CommandCode answers 429 under load and 503 when it is overloaded. The two
# are told apart, because a benchmark that hides the difference is not a
# benchmark. A request that never got an answer (status 0) is a fault of the
# path in front of the provider.
def labels_with(codes):
    return [
        c["label"]
        for c in cases
        if any((c.get("statuses") or {}).get(str(code)) for code in codes)
    ]


rate_limited = labels_with([429])
overloaded = labels_with([503])
other_http = labels_with([400, 401, 402, 403, 404, 408, 500, 502, 504])
no_answer = labels_with([0])
reasons = []
incomplete = [c["label"] for c in cases if not c.get("complete", True)]
if incomplete:
    reasons.append(
        "the workload did not run to the end in: "
        + ", ".join(incomplete)
        + " (a planned request without a result measures nothing)"
    )
if refused:
    reasons.append("the provider refused every request of: " + ", ".join(refused))
if rate_limited:
    reasons.append(
        "the provider refused requests with 429 in: "
        + ", ".join(rate_limited)
        + " (a rate limit of the provider, not a fault of a gateway)"
    )
if overloaded:
    reasons.append(
        "the provider was overloaded and answered 503 in: "
        + ", ".join(overloaded)
        + " (the same in both gateways)"
    )
if other_http:
    reasons.append("the upstream answered with an error status in: " + ", ".join(other_http))
if no_answer:
    reasons.append("the path in front of the provider did not answer in: " + ", ".join(no_answer))
if graceful_ok != "true":
    reasons.append("the stream in flight was not drained without a truncation")
verdict = "GO" if not reasons else "NO-GO"
blocker = "" if not reasons else "; ".join(reasons)

# The comparison of the two gateways over the same workload.
comparison = []
for gateway in ("bifrost", "litellm"):
    own = [c for c in cases if c["label"].startswith(gateway + "-")]
    if not own:
        continue
    statuses = {}
    for case in own:
        for code, count in (case.get("statuses") or {}).items():
            statuses[code] = statuses.get(code, 0) + count
    comparison.append({
        "gateway": gateway,
        "requests": sum(c["requests"] for c in own),
        "ok": sum(c["ok"] for c in own),
        "errors": sum(c.get("errors", 0) for c in own),
        "statuses": statuses,
        "p95_ms_max": max([c["p95_ms"] for c in own if c.get("p95_ms") is not None] or [0]),
    })

document = {
    "issue": 181,
    "date": os.environ.get("BENCH_DATE", ""),
    "status": "measured",
    "verdict": verdict,
    "verdict_reasons": reasons,
    "blocker": blocker,
    "gate": "the Bifrost gateway is compared with the LiteLLM baseline on the same workload",
    "components": {
        "bifrost": bifrost_image,
        "litellm": litellm_image,
        "controller": "the controller of this repository, built from the source",
        "provider": "CommandCode",
        "model": model,
        "model_alias": alias,
        "upstream_model": upstream_model,
        "api_base": api_base,
        "config_source": config_source,
    },
    "cases": cases,
    "comparison": comparison,
    "resources": resources,
    "graceful_shutdown": {
        "stream_in_flight": True,
        "client_received_the_stream": graceful_ok == "true",
        "attempts": int(os.environ.get("BENCH_GRACEFUL_ATTEMPTS", "0")),
        "container_exit_code": exit_code,
        "container_oom_killed": oom_killed == "true",
    },
    "usage_outcomes": outcomes,
    "usage_rows": sum(outcomes.values()),
    "content_policy": "No prompt, provider response, tool payload or credential is stored.",
}
with open(report, "w") as handle:
    handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
print("wrote", report)
PYEOF
