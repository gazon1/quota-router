#!/bin/sh
# Run MiniMax Code (MCode) on a route the Quota Controller picked.
#
# The launcher asks the controller for exactly one route, writes a private
# MCode config that points at the LiteLLM proxy - never at the controller - and
# hands MCode the alias the controller returned. It fails closed: a controller
# outage, a 409 no-route answer or a malformed decision stops the run instead
# of guessing a route. The route is chosen once, before the run; MCode never
# asks again, so a run cannot switch routes in the middle.
#
# Only the proxy's master key reaches MCode. The provider keys stay in the
# proxy's own secret mechanism.
#
# Usage:
#   QUOTA_ROUTER_BASE_URL=http://127.0.0.1:18091 \
#   QUOTA_ROUTER_AUTH__TOKEN=... \
#   LITELLM_BASE_URL=http://127.0.0.1:14011 \
#   LITELLM_MASTER_KEY=... \
#   deploy/mcode/run-mcode-route.sh [--alias <alias>] [--task-class <class>] \
#       [--capabilities streaming,tool_calling] [--session <mcode-session-id>] \
#       <mcode exec arguments...>
#
#   deploy/mcode/run-mcode-route.sh --config-only <alias>
#
# --session names the MCode session the run belongs to. It is one identity for
# both sides: the controller keys its session affinity by it, and MCode resumes
# the session it names. Without it the run is invocation-scoped - the
# controller gets a fresh id and MCode starts a session of its own - so the
# launcher does not claim an affinity across a resume in that case.
#
# --config-only writes the MCode config for one alias to stdout and exits. It
# touches no controller: the acceptance matrix uses it for the legs that run
# MCode against the proxy without the controller's policy (docs/mcode-byok-
# verification.md).
#
# Exit codes:
#   0  the run finished with MCode's own exit code
#   2  the launcher was used wrongly or an environment variable is missing
#   3  the controller answered 409: no route (the reason code is printed)
#   4  the controller is unreachable or answered an unexpected status
#   5  the controller's answer was not a usable decision
set -eu

PROG=$(basename "$0")
MCODE_BIN=${MCODE_BIN:-mcode}

die() {
	echo "$PROG: $*" >&2
	exit "${2:-2}"
}

need() {
	eval "value=\${$1:-}"
	[ -n "$value" ] || die "$1 is not set"
}

# The MCode config. The key is an environment reference, so the file holds no
# credential; the file is private anyway.
#
# $1 is the alias the run uses, $2 the file to write, $3 the decision id (may
# be empty). The alias is the model id the proxy serves, so the proxy resolves
# it to the provider behind it.
#
# The config declares no context or output limit: the launcher has no verified
# number to declare. The catalogue holds the verified limits (docs/model-
# catalogue.md), and a limit nobody measured is worse than none - MCode plans
# its context against what it is told.
#
# The decision id travels as a request header, so the usage row of the run can
# be tied to the decision that routed it (docs/request-usage.md).
write_config() {
DECISION_HEADER=""
if [ -n "${3:-}" ]; then
	DECISION_HEADER="
      headers:
        x-quota-router-decision-id: \"$3\""
fi
cat >"$2" <<EOF
# Written by run-mcode-route.sh. The model below was chosen for this run only;
# MCode is pointed at the LiteLLM proxy, not at the controller.
defaultModel: "custom_provider:litellm/$1"
custom_provider:
  litellm:
    name: LiteLLM (quota-router)
    kind: custom
    enabled: true
    api: openai-completions
    options:
      baseURL: "${LITELLM_BASE_URL%/}/v1"
      authMode: api-key
      apiKey: \${LITELLM_MASTER_KEY}$DECISION_HEADER
    models:
      "$1":
        name: "$1"
        tool_call: true
        temperature: true
        modalities:
          input:
            - text
          output:
            - text
EOF
}

ALIAS=""
TASK_CLASS="coding"
SESSION_ID=""
# The capabilities the run needs. They are what the controller matches the
# catalogue against, so a run must ask for what it really uses: asking for
# tool calling on a model whose catalogue entry claims none is a 409.
CAPABILITIES="streaming,tool_calling"
CONFIG_ONLY=""
while [ $# -gt 0 ]; do
	case "$1" in
	--alias)
		[ $# -ge 2 ] || die "--alias needs a value"
		ALIAS=$2
		shift 2
		;;
	--task-class)
		[ $# -ge 2 ] || die "--task-class needs a value"
		TASK_CLASS=$2
		shift 2
		;;
	--session)
		[ $# -ge 2 ] || die "--session needs a value"
		SESSION_ID=$2
		shift 2
		;;
	--capabilities)
		[ $# -ge 2 ] || die "--capabilities needs a value"
		CAPABILITIES=$2
		shift 2
		;;
	--config-only)
		[ $# -ge 2 ] || die "--config-only needs an alias"
		CONFIG_ONLY=$2
		shift 2
		;;
	--)
		shift
		break
		;;
	*)
		break
		;;
	esac
done

if [ -n "$CONFIG_ONLY" ]; then
	need LITELLM_BASE_URL
	need LITELLM_MASTER_KEY
	TMP=$(mktemp)
	write_config "$CONFIG_ONLY" "$TMP"
	cat "$TMP"
	rm -f "$TMP"
	exit 0
fi

[ $# -gt 0 ] || die "no MCode arguments given (the prompt is one of them)"

need QUOTA_ROUTER_BASE_URL
need QUOTA_ROUTER_AUTH__TOKEN
need LITELLM_BASE_URL
need LITELLM_MASTER_KEY
command -v "$MCODE_BIN" >/dev/null 2>&1 || die "the MCode binary '$MCODE_BIN' is not on PATH"

# The caller may hand MCode its own --session among the MCode arguments. It
# names the same session, so the launcher adopts it as the run's identity
# instead of running with two identities that only share a name. Two different
# ids are a contradiction the launcher refuses, not a choice it makes.
SESSION_FROM_ARGS=""
previous=""
for argument in "$@"; do
	if [ "$previous" = "--session" ]; then
		if [ -n "$SESSION_ID" ] && [ "$SESSION_ID" != "$argument" ]; then
			die "two different sessions were named ($SESSION_ID and $argument)"
		fi
		SESSION_ID=$argument
		SESSION_FROM_ARGS=1
		break
	fi
	previous=$argument
done

if [ -z "$SESSION_ID" ]; then
	# No session was named, so the run is invocation-scoped: the controller
	# gets an id of its own and MCode starts a session of its own. Nothing
	# ties the two together, so nothing may claim an affinity across a
	# resume.
	SESSION_ID="mcode-$(cat /proc/sys/kernel/random/uuid 2>/dev/null || date +%s)-$$"
	SESSION_SCOPE="invocation"
else
	# The named session is the run's identity on both sides. MCode resumes it
	# and the controller pins the route to it, so the next run that names the
	# same session keeps the same route.
	SESSION_SCOPE="affinity"
fi

WORKDIR=$(mktemp -d)
chmod 700 "$WORKDIR"
cleanup() {
	rm -rf "$WORKDIR"
}
trap cleanup EXIT INT TERM

# The route request. The capabilities are what the run needs, not what MCode
# might use: the launcher never sends a prompt, a tool payload or a source
# file to the controller.
python3 - "$WORKDIR/request.json" "$SESSION_ID" "$TASK_CLASS" "$ALIAS" "$CAPABILITIES" <<'PY'
import json, sys
path, session_id, task_class, alias, capabilities = sys.argv[1:6]
wanted = {name.strip() for name in capabilities.split(",") if name.strip()}
unknown = wanted - {"streaming", "tool_calling", "structured_output"}
if unknown:
    sys.exit("unknown capability: " + ", ".join(sorted(unknown)))
request = {
    "version": 1,
    "session_id": session_id,
    "capabilities": {
        "streaming": "streaming" in wanted,
        "tool_calling": "tool_calling" in wanted,
        "structured_output": "structured_output" in wanted,
    },
    "task_class": task_class,
}
if alias:
    request["override"] = {"model_alias": alias}
with open(path, "w", encoding="utf-8") as handle:
    json.dump(request, handle)
PY

# The decision. A connection failure, a non-200/409 status and a body that is
# not a decision are three different failures, and all three stop the run.
STATUS=$(curl -sS -o "$WORKDIR/decision.json" -w '%{http_code}' \
	-X POST "${QUOTA_ROUTER_BASE_URL%/}/v1/route" \
	-H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
	-H 'Content-Type: application/json' \
	--data-binary "@$WORKDIR/request.json") || {
	echo "$PROG: the controller at $QUOTA_ROUTER_BASE_URL is unreachable" >&2
	exit 4
}

case "$STATUS" in
200) ;;
409)
	REASON=$(python3 - "$WORKDIR/decision.json" <<'PY' 2>/dev/null || echo unknown
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as handle:
        body = json.load(handle)
    decision = body.get("decision") or {}
    print(decision.get("no_route_reason_code") or "unknown")
except Exception:
    print("unknown")
PY
	)
	echo "$PROG: the controller has no route for this request ($REASON)" >&2
	exit 3
	;;
*)
	echo "$PROG: the controller answered HTTP $STATUS" >&2
	exit 4
	;;
esac

# The decision the controller made. The whole contract is checked by one
# parser, so a half-usable answer never reaches MCode: the alias has to be a
# name the proxy can serve, and the decision id has to be there and look like
# one. The two values are printed on two lines.
DECISIONS=$(python3 - "$WORKDIR/decision.json" <<'PY' || exit 5
import json, re, sys

ALIAS = re.compile(r"^[A-Za-z0-9._/-]{1,128}$")
DECISION_ID = re.compile(r"^[0-9a-f]{16,64}$")

try:
    with open(sys.argv[1], encoding="utf-8") as handle:
        body = json.load(handle)
except Exception:
    sys.exit("the answer is not JSON")
if not isinstance(body, dict):
    sys.exit("the answer is not an object")
decision = body.get("decision")
if not isinstance(decision, dict):
    sys.exit("the answer carries no decision")
alias = decision.get("selected_alias")
if not isinstance(alias, str) or not ALIAS.match(alias):
    sys.exit("the decision names no usable alias")
decision_id = decision.get("decision_id")
if not isinstance(decision_id, str) or not DECISION_ID.match(decision_id):
    sys.exit("the decision names no usable decision id")
print(alias)
print(decision_id)
PY
) || {
	echo "$PROG: the controller's answer is not a usable decision" >&2
	exit 5
}
DECISION=$(printf '%s\n' "$DECISIONS" | head -1)
DECISION_ID=$(printf '%s\n' "$DECISIONS" | tail -1)

# The decision id is exported so a caller can log it next to the run. It is the
# join key of the run's usage row: the launcher sends it in a request header
# and the proxy relays that claim into the row (docs/request-usage.md). The
# claim is the client's own statement - the proxy relays it and never checks
# it - so the row is tied to the decision, not confirmed by it.
QUOTA_ROUTER_DECISION_ID=$DECISION_ID
export QUOTA_ROUTER_DECISION_ID

write_config "$DECISION" "$WORKDIR/config.yaml" "$DECISION_ID"
chmod 600 "$WORKDIR/config.yaml"

echo "$PROG: route=$DECISION decision_id=${DECISION_ID:-none} session=$SESSION_ID scope=$SESSION_SCOPE"

# The session argument goes to MCode as well: the id the controller keys its
# affinity by has to be the session MCode actually resumes, or the two are two
# different things that only share a name. A --session the caller already
# passed to MCode is left where it is.
if [ "$SESSION_SCOPE" = "affinity" ] && [ -z "$SESSION_FROM_ARGS" ]; then
	set -- --session "$SESSION_ID" "$@"
fi

"$MCODE_BIN" exec --config "$WORKDIR/config.yaml" \
	--model "custom_provider:litellm/$DECISION" "$@"
exit $?
