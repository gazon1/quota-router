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
# proxy's own secret mechanism. The controller's token never reaches a
# command line either: the route request goes through a helper that reads
# the token from the environment, so a process listing shows no secret.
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
# verification.md). The alias is checked here exactly as it is in a full run,
# so no unchecked alias ever reaches the configuration.
#
# The route request is bounded. QUOTA_ROUTER_CONNECT_TIMEOUT (default 5
# seconds) says how long the launcher waits for the connection and
# QUOTA_ROUTER_REQUEST_TIMEOUT (default 30 seconds) how long it waits for the
# answer; a controller that accepts the connection and never answers ends the
# run with exit 4 instead of holding it forever.
#
# Exit codes:
#   0  the run finished with MCode's own exit code
#   2  the launcher was used wrongly or an environment variable is missing
#   3  the controller answered 409: no route (the reason code is printed)
#   4  the controller is unreachable, timed out or answered an unexpected status
#   5  the controller's answer was not a usable decision
set -eu

PROG=$(basename "$0")
MCODE_BIN=${MCODE_BIN:-mcode}
# The rules of the configuration file and of the decision live in one script,
# so the launcher and its --config-only mode cannot drift apart.
CONFIG_HELPER=${CONFIG_HELPER:-$(cd "$(dirname "$0")" && pwd)/mcode-config.py}
# The route request goes through a helper, so the token is never in the
# arguments of a process: a process listing shows them.
HTTP_HELPER=${HTTP_HELPER:-$(cd "$(dirname "$0")" && pwd)/http-request.py}
# The children are ended the way the acceptance harness ends them. One
# mechanism for both, so a child of the launcher cannot outlive it.
. "$(cd "$(dirname "$0")" && pwd)/harness.sh"

# The controller is local, so a route request is short. The launcher waits a
# bounded time and gives up instead of hanging the operator's run: a
# controller that accepts the connection and never answers must not hold the
# run forever.
CONNECT_TIMEOUT=${QUOTA_ROUTER_CONNECT_TIMEOUT:-5}
REQUEST_TIMEOUT=${QUOTA_ROUTER_REQUEST_TIMEOUT:-30}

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
#
# The helper owns the alias rules and writes the file, so an alias that is not
# usable never reaches the configuration - in this mode and in --config-only.
write_config() {
	python3 "$CONFIG_HELPER" write \
		--alias "$1" --path "$2" --base-url "${LITELLM_BASE_URL%/}/v1" \
		${3:+--decision-id "$3"}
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
	# The alias is checked here too: this mode writes the configuration
	# without an answer from the controller, so an unchecked alias would be
	# the one way into the file.
	write_config "$CONFIG_ONLY" "$TMP" || exit 2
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
#
# Every argument is scanned, not only the first --session: two different ids
# among the MCode arguments are as much a contradiction as one id on each
# side, and the run must not start with an identity nobody can name.
#
# A repeated --session among the MCode arguments is refused too: MCode would
# see the flag twice, and how a given CLI reads a repeated flag is not the
# launcher's to rely on. One session, one flag.
SESSION_FROM_ARGS=""
waiting_for_session=0
for argument in "$@"; do
	if [ "$waiting_for_session" = "1" ]; then
		waiting_for_session=0
		[ -n "$argument" ] || die "--session needs a value"
		if [ -n "$SESSION_ID" ] && [ "$SESSION_ID" != "$argument" ]; then
			die "two different sessions were named ($SESSION_ID and $argument)"
		fi
		if [ "$SESSION_FROM_ARGS" = "1" ]; then
			# MCode would see the flag twice. How a CLI reads a repeated flag
			# is the CLI's own business, so the launcher refuses instead of
			# relying on it: one session, one flag.
			die "the session was named twice"
		fi
		SESSION_ID=$argument
		SESSION_FROM_ARGS=1
		continue
	fi
	if [ "$argument" = "--session" ]; then
		waiting_for_session=1
	fi
done
[ "$waiting_for_session" = "0" ] || die "--session needs a value"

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
# The child the launcher is waiting for: the route request, or MCode itself.
# A signal stops it, so an interrupted run leaves nothing running behind it.
CHILD_PID=""
cleanup() {
	rm -rf "$WORKDIR"
}
stop_child() {
	[ -n "$CHILD_PID" ] || return 0
	# The group goes with the child: a tool call the run had started must not
	# keep running after the run ended. The soft signal comes first, the whole
	# group gets a bounded grace, and then the kill that cannot be refused
	# ends what is left of it - so the handler cannot hang on a child that
	# ignores the signal, and the cleanup still runs.
	harness_kill "$CHILD_PID" "$1" ||
		echo "$PROG: the child group could not be ended (pid/pgid: ${HARNESS_UNSTOPPED:-})" >&2
	CHILD_PID=""
}
# A signal ends the run. The EXIT trap alone would clean up and then let the
# script carry on with files that are already gone, so INT and TERM have their
# own handlers: they stop the child, remove the temporary files and leave with
# the code that says which signal it was - 130 for SIGINT, 143 for SIGTERM -
# so a caller can tell an interrupted run from a failed one.
on_interrupt() {
	stop_child INT
	cleanup
	exit 130
}
on_terminate() {
	stop_child TERM
	cleanup
	exit 143
}
trap cleanup EXIT
trap on_interrupt INT
trap on_terminate TERM

# Every child of this launcher leads its own process group. A signal then
# reaches the whole group, so a tool call MCode had started stops with the
# run instead of outliving it. The group kill falls back to the child alone, so
# a shell without job control still stops the child itself.
#
# A shell's job control cannot be relied on for this: it needs a terminal, and
# dash refuses it without one ("can't access tty"), so on a machine without a
# terminal every child would share the launcher's group and the group kill
# would have nothing to kill. The child therefore sets the group itself.
#
# The child also takes the default SIGINT. A shell ignores SIGINT in a
# background command when job control is off, and an ignored signal cannot be
# forwarded: the run would keep going after the operator pressed Ctrl-C.
#
# The wrapper comes from the harness library, so the launcher and the matrix
# give their children the same group.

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
#
# The request is bounded: a controller that accepts the connection and never
# answers must not hold the operator's run forever, so the launcher gives up
# after the connect timeout and after the request timeout, and says which of
# the two it was.
#
# The request runs in the background and the launcher waits for it: a shell
# that waits for a foreground child cannot run its trap until the child is
# gone, so an interrupted run would keep waiting for a controller that never
# answers. The wait is bounded as well, so a request that does not end cannot
# hold the run.
#
# The token is not in the arguments of the request: the helper reads it from
# the environment, so a process listing never shows it.
set +e
python3 -c "$HARNESS_CHILD_WRAPPER" "$HTTP_HELPER" \
	--url "${QUOTA_ROUTER_BASE_URL%/}/v1/route" --method POST \
	--data-file "$WORKDIR/request.json" \
	--header "Content-Type: application/json" \
	--token-env QUOTA_ROUTER_AUTH__TOKEN \
	--connect-timeout "$CONNECT_TIMEOUT" --timeout "$REQUEST_TIMEOUT" \
	--body-out "$WORKDIR/decision.json" --status-out "$WORKDIR/status" \
	>"$WORKDIR/request.out" 2>"$WORKDIR/request.err" &
CHILD_PID=$!
# The wait is bounded and interruptible. The shell waits a second at a time,
# so a signal reaches the launcher while it waits for the answer, and the
# request may not outlast the timeouts it was given.
ROUTE_WAIT=$(python3 -c 'import sys; print(int(float(sys.argv[1]) + float(sys.argv[2]) + 5))' \
	"$CONNECT_TIMEOUT" "$REQUEST_TIMEOUT")
ROUTE_LEFT=$ROUTE_WAIT
while [ "$ROUTE_LEFT" -gt 0 ]; do
	if [ "$(harness_wait_for "$CHILD_PID" 1)" = "gone" ]; then
		break
	fi
	ROUTE_LEFT=$((ROUTE_LEFT - 1))
done
if [ "$ROUTE_LEFT" -le 0 ]; then
	# The request did not end in time: it is stopped and the controller is
	# said to have not answered.
	harness_kill "$CHILD_PID" TERM
	ROUTE_CODE=4
else
	wait "$CHILD_PID"
	ROUTE_CODE=$?
fi
CHILD_PID=""
set -e
if [ "$ROUTE_CODE" -ne 0 ]; then
	REASON=$(head -1 "$WORKDIR/request.err" 2>/dev/null || true)
	[ -n "$REASON" ] || REASON="the request did not end in time"
	echo "$PROG: the controller at $QUOTA_ROUTER_BASE_URL did not answer: $REASON" >&2
	exit 4
fi
STATUS=$(cat "$WORKDIR/status")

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

# The decision the controller made. The whole contract is checked by the
# helper, so a half-usable answer never reaches MCode: the alias has to be a
# name the proxy can serve, and the decision id has to be there and look like
# one. The helper prints the two values on two lines.
DECISIONS=$(python3 "$CONFIG_HELPER" decision --path "$WORKDIR/decision.json") || {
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

# MCode runs in the background for the same reason the route request does: a
# signal has to reach the launcher at once, and the launcher stops the child
# itself. MCode's own exit code is the launcher's exit code.
#
# The wait is the harness's one: it ends what is left of the group MCode led
# when MCode ends by itself. A tool call MCode started that kept running would
# otherwise stay behind with nobody to end it, while the launcher reports
# that the run is over. The exit code of MCode is not touched by that.
python3 -c "$HARNESS_CHILD_WRAPPER" "$MCODE_BIN" exec --config "$WORKDIR/config.yaml" \
	--model "custom_provider:litellm/$DECISION" "$@" &
CHILD_PID=$!
set +e
harness_wait "$CHILD_PID"
CODE=$?
set -e
CHILD_PID=""
exit "$CODE"
