#!/bin/sh
# Operator acceptance matrix for MiniMax Code (MCode) against the Quota
# Router stack (issues #121, #122, #124).
#
# Every leg states what it expected and what it observed. A leg that cannot
# run is reported as SKIPPED, never as a pass, and a leg that fails is a
# failure of the product, not of the operator's setup.
#
# The exit code is the verdict of the run:
#   0    every leg passed, was skipped or informed - the run is complete
#   1    a leg failed
#   2    the matrix was called wrongly
#   3    no leg failed, but the run left a gap in the coverage
#   130  the run was interrupted (SIGINT)
#   143  the run was terminated (SIGTERM)
#
# Usage:
#   QUOTA_ROUTER_BASE_URL=http://127.0.0.1:18091 \
#   QUOTA_ROUTER_AUTH__TOKEN=... \
#   LITELLM_BASE_URL=http://127.0.0.1:14011 \
#   LITELLM_MASTER_KEY=... \
#   deploy/mcode/acceptance-matrix.sh
#
# Optional:
#   MCODE_BIN               the MCode binary (default: mcode)
#   QUOTA_ROUTER_CONTAINER  the controller container, for the accounting and
#                           recovery legs (without it they are skipped)
#   QUOTA_ROUTER_DB_PATH    the controller's database inside the container
#                           (default: /var/lib/quota-router/quota-router.db)
#   RESULT_DIR              where the JSONL results are written
#                           (default: build/diagnostics/mcode-acceptance)
#   QUOTA_ROUTER_ALLOW_PAID_MODELS
#                           "1" lets the matrix run an alias that reaches a
#                           paid Command Code model. It is off by default: the
#                           weekly subscription quota of the operator is not
#                           something an acceptance run may spend.
#
# The matrix drives the operator's own credentials: the provider keys stay in
# the proxy's secret mechanism and only the proxy's master key reaches MCode.
# No prompt, tool payload or credential is written to the results.
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
LAUNCHER="$REPO/deploy/mcode/run-mcode-route.sh"
CONTAINER_HELPER="$REPO/deploy/mcode/acceptance-container.py"
# The requests go through a helper, so the controller's token and the proxy's
# master key are never in the arguments of a process: a process listing shows
# every argument of every process of the machine.
HTTP_HELPER="$REPO/deploy/mcode/http-request.py"
# The controller binary inside the container. It takes the database snapshot
# the matrix reads (see sync_db).
CONTROLLER_BIN=${CONTROLLER_BIN:-/usr/local/bin/quota-controller}
MCODE_BIN=${MCODE_BIN:-mcode}
RESULT_DIR=${RESULT_DIR:-$REPO/build/diagnostics/mcode-acceptance}
ALIASES=${ALIASES:-fast,free-coding}
# The alias list is comma separated, like the catalogue's task list.
ALIAS_LIST=$(printf '%s' "$ALIASES" | tr ',' ' ')

need() {
	eval "value=\${$1:-}"
	[ -n "$value" ] || {
		echo "$1 is not set" >&2
		exit 2
	}
}

need QUOTA_ROUTER_BASE_URL
need QUOTA_ROUTER_AUTH__TOKEN
BASE_URL=$QUOTA_ROUTER_BASE_URL
need LITELLM_BASE_URL
need LITELLM_MASTER_KEY
command -v "$MCODE_BIN" >/dev/null 2>&1 || {
	echo "the MCode binary '$MCODE_BIN' is not on PATH" >&2
	exit 2
}

WORK=$(mktemp -d)
chmod 700 "$WORK"
# The controller container belongs to the operator. If this script stops it,
# it starts it again - on every way out of the script, including a signal.
#
# The container is named by the environment, but a name is not an identity: a
# container that takes the name in the meantime must not be stopped, and must
# not be started either. So the helper answers with the id of the container it
# accepted, and that id is what is stopped, what is started again and what the
# database is read from.
#
# The check happens before the first read: a container that is not the
# acceptance controller has a database this matrix must not touch.
CONTROLLER_STOPPED=""
CONTAINER_ID=""
CONTAINER_REFUSAL=""
if [ -n "${QUOTA_ROUTER_CONTAINER:-}" ]; then
	if python3 "$CONTAINER_HELPER" check "$QUOTA_ROUTER_CONTAINER" \
		>"$WORK/ownership.id" 2>"$WORK/ownership.txt"; then
		CONTAINER_ID=$(head -1 "$WORK/ownership.id")
		[ -n "$CONTAINER_ID" ] ||
			CONTAINER_REFUSAL="the container $QUOTA_ROUTER_CONTAINER was accepted but carries no id"
	else
		CONTAINER_REFUSAL=$(head -1 "$WORK/ownership.txt")
		[ -n "$CONTAINER_REFUSAL" ] ||
			CONTAINER_REFUSAL="the container $QUOTA_ROUTER_CONTAINER is not the acceptance controller"
	fi
else
	CONTAINER_REFUSAL="no QUOTA_ROUTER_CONTAINER"
fi
# The children the matrix starts. A signal must take them with it: a stub
# server or an agent run that outlives the matrix is a process nobody owns.
#
# They are all started through the harness, which runs every child in the
# background, in a process group of its own, and waits for it. A foreground
# command would keep the shell from running its trap until that command is
# over - so the controller would stay stopped until then.
. "$REPO/deploy/mcode/harness.sh"
# The cleanup of the run: the children first, then the controller, then the
# temporary files. It is a library of its own, so the order it keeps can be
# tested without running the whole matrix.
. "$REPO/deploy/mcode/matrix-cleanup.sh"
restore_controller() {
	[ -n "$CONTROLLER_STOPPED" ] || return 0
	# The start is retried by the helper: a start that races a stop that is
	# still running would leave the container stopped.
	if python3 "$CONTAINER_HELPER" start --id "$CONTAINER_ID" >"$WORK/restore.txt" 2>&1; then
		echo "the controller container $CONTAINER_ID runs again"
		CONTROLLER_STOPPED=""
		return 0
	fi
	echo "the controller container $CONTAINER_ID could not be started again: $(head -1 "$WORK/restore.txt")" >&2
	return 1
}
matrix_traps

# MCode keeps its sessions in its own data dir. The matrix uses a private one,
# so the operator's running MCode is not disturbed.
MINIMAX_DATA_DIR=${MINIMAX_DATA_DIR:-$WORK/data}
export MINIMAX_DATA_DIR
mkdir -p "$MINIMAX_DATA_DIR"

mkdir -p "$RESULT_DIR"
# Every run has a result file of its own: two runs that start in the same
# second must not write into the same file.
RESULT_FILE=$(mktemp "$RESULT_DIR/$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX-matrix.jsonl")

result() {
	python3 "$REPO/deploy/mcode/record-result.py" "$RESULT_FILE" "$1" "$2" "$3"
	printf '  %-32s %-8s %s\n' "$1" "$2" "$3"
}

# The MCode config of one alias, written by the launcher so both scripts share
# one description of the MCode side.
write_config() {
	harness_run "$WORK/config-$1.yaml" "$WORK/config-$1.err" "$LAUNCHER" --config-only "$1"
	chmod 600 "$WORK/config-$1.yaml"
}

# mcode_run <alias> <arguments...>: the exit code is the answer, the output is
# in $WORK/run.out and $WORK/run.err.
mcode_run() {
	alias=$1
	shift
	set +e
	harness_run "$WORK/run.out" "$WORK/run.err" \
		"$MCODE_BIN" exec --config "$WORK/config-$alias.yaml" \
		--model "custom_provider:litellm/$alias" "$@"
	code=$?
	set -e
	return $code
}

# The first line of MCode's error output, with anything that looks like a
# credential removed.
error_class() {
	sed -e 's/sk-[A-Za-z0-9_-]*/<redacted>/g' \
		-e 's/user_[A-Za-z0-9]*/<redacted>/g' \
		"${1:-$WORK/run.err}" 2>/dev/null | head -1 | cut -c1-160
}

# The controller's own view of its providers: the quota state and the health
# state of each, with the reason of each. A leg that reports "no route" says
# it with the controller's own words, so the reason is the observed state and
# not a guess of the matrix.
provider_states() {
	python3 "$HTTP_HELPER" --url "${QUOTA_ROUTER_BASE_URL%/}/v1/status" \
		--token-env QUOTA_ROUTER_AUTH__TOKEN \
		--connect-timeout 2 --timeout 5 2>/dev/null |
		python3 -c '
import json
import sys

try:
    doc = json.load(sys.stdin)
except Exception:
    print("the status of the controller is unreadable")
    raise SystemExit(0)
parts = []
for provider in doc.get("providers") or []:
    health = provider.get("health") or {}
    quota = provider.get("quota") or {}
    hstate = health.get("state") or "unobserved"
    if health.get("reason"):
        hstate += " (" + health["reason"] + ")"
    qstate = quota.get("state") or "unobserved"
    if quota.get("unknown_reason"):
        qstate += " (" + quota["unknown_reason"] + ")"
    parts.append("%s: health %s, quota %s" % (provider.get("provider") or "?", hstate, qstate))
print("; ".join(parts) or "the controller knows no provider")
'
}

# The catalogue of the controller: the alias, the provider behind it and the
# model id it reaches. The guard below needs the model, not the alias - only
# the catalogue knows which model a route reaches.
#
# The read is the status of the controller, and it is read once: every leg
# that may spend a model reads it from here. A status that could not be read
# leaves an empty file behind, and an empty catalogue is never permission to
# run - the guard fails closed, so an unreadable catalogue refuses the run
# instead of allowing it.
CATALOGUE_HELPER="$REPO/deploy/mcode/catalogue.py"
STATUS_FILE="$WORK/status.json"

# The operator's word that a paid model may be spent. Without it, an alias
# that reaches a paid Command Code model is not run: the weekly subscription
# quota of the operator is not something an acceptance run may spend.
#
# The word lifts the refusal of a paid model and nothing else. It never turns
# an unknown model into a verifiably safe one.
ALLOW_PAID_MODELS=${QUOTA_ROUTER_ALLOW_PAID_MODELS:-0}
if [ "$ALLOW_PAID_MODELS" = "1" ]; then
	ALLOW_PAID_FLAG="--allow-paid"
else
	ALLOW_PAID_FLAG=""
fi

# Why an alias may not run, or nothing when it may.
#
# The free tier is the provider's own marker: a Command Code model id ends with
# ":free" when it is on the free tier, and every other model of that provider
# is on the paid tier. An alias the catalogue does not hold is refused too: the
# model it reaches is unknown, and an unknown model is not a free one.
#
# The rules live in the helper, so the matrix and its tests share one
# description of them.
refusal_of() {
	set +e
	reason=$(python3 "$CATALOGUE_HELPER" alias --status "$STATUS_FILE" \
		$ALLOW_PAID_FLAG "$1" 2>&1)
	code=$?
	set -e
	if [ "$code" -eq 0 ]; then
		return 0
	fi
	if [ -z "$reason" ]; then
		reason="the controller's catalogue could not be read, so the model is unknown"
	fi
	printf '%s' "$reason"
	return 0
}

# Why a run without a named alias may not run, or nothing when it may. The
# controller chooses the model there, so every model of the catalogue has to
# be one the run may spend - and the catalogue has to be known at all.
default_route_refusal() {
	set +e
	reason=$(python3 "$CATALOGUE_HELPER" default --status "$STATUS_FILE" \
		$ALLOW_PAID_FLAG 2>&1)
	code=$?
	set -e
	if [ "$code" -eq 0 ]; then
		return 0
	fi
	if [ -z "$reason" ]; then
		reason="the controller's catalogue could not be read, so the model is unknown"
	fi
	printf '%s' "$reason"
	return 0
}

# A consistent snapshot of the controller's database.
#
# The database is SQLite in WAL mode and the controller keeps writing while the
# matrix reads, so the files cannot be copied one by one: a copy of the main
# file and a copy of the WAL taken at different moments are not one database,
# and a torn copy reads as a database that lost rows. The controller takes the
# snapshot itself, with VACUUM INTO, and verifies the file before it returns.
#
# The snapshot is a single self-contained file, so a read needs no -wal or
# -shm beside it, and a snapshot that could not be taken is a failed read -
# never an empty database. The helper owns the whole reading, so the matrix
# and its tests share one description of it.
DB_HELPER="$REPO/deploy/mcode/controller-db.py"
DB_PATH=${QUOTA_ROUTER_DB_PATH:-/var/lib/quota-router/quota-router.db}
SNAPSHOT="$WORK/db/snapshot.db"
# The database is read by the id of the container the ownership check
# accepted, never by the name from the environment: a name is not an identity.
# The helper checks the labels of that id again before every copy, so a
# container that is not the acceptance controller is never read.
sync_db() {
	[ -n "$CONTAINER_ID" ] || return 1
	mkdir -p "$WORK/db"
	python3 "$DB_HELPER" snapshot --container "$CONTAINER_ID" \
		--db "$DB_PATH" --out "$SNAPSHOT" --controller-bin "$CONTROLLER_BIN" \
		>/dev/null 2>&1
}

# The number of usage rows the controller holds, or -1 when the controller's
# database is not reachable.
usage_rows() {
	sync_db || {
		echo -1
		return
	}
	python3 "$DB_HELPER" count --file "$SNAPSHOT" 2>/dev/null || echo -1
}

# The highest row id the controller holds, or -1 when the database is not
# reachable. Rows are numbered, so an id names the rows that came after it.
usage_max_id() {
	sync_db || {
		echo -1
		return
	}
	python3 "$DB_HELPER" max-id --file "$SNAPSHOT" 2>/dev/null || echo -1
}

# The number of finished requests that came after a row id and belong to one
# model: the rows of the run the matrix made, not of anybody else's. The
# model is the second argument, the alias the run used.
usage_success_rows_after_model() {
	sync_db || {
		echo -1
		return
	}
	python3 "$DB_HELPER" count --file "$SNAPSHOT" --after-id "$1" --model "$2" \
		--source litellm.proxy --outcome SUCCESS 2>/dev/null || echo -1
}

# The last usage rows, redacted: no request id, no credential, no prompt.
usage_tail() {
	[ -n "$CONTAINER_ID" ] || {
		echo "no controller container"
		return
	}
	sync_db || {
		echo "no rows"
		return
	}
	python3 "$DB_HELPER" tail --file "$SNAPSHOT" 2>/dev/null || echo "no rows"
}

# Wait for the row of one request, bounded.
#
# A usage report leaves the request path - the proxy posts it in the
# background - so the row of a request can arrive after the request itself is
# over. A reader that looks once would call that a failure, so the reader
# waits. When it gives up it says what it saw, and the leg says it too: a
# failure has to be readable.
#
# $1 names the request: a decision id for a run the launcher drove, or the
# arguments of the helper's filters for a run it did not. The count is printed
# on stdout; the diagnostics are left in $WORK/await.err.
USAGE_WAIT_TIMEOUT=${QUOTA_ROUTER_USAGE_WAIT_TIMEOUT:-30}
usage_await() {
	[ -n "$CONTAINER_ID" ] || return 1
	mkdir -p "$WORK/db"
	python3 "$DB_HELPER" await --container "$CONTAINER_ID" \
		--db "$DB_PATH" --out "$SNAPSHOT" --timeout "$USAGE_WAIT_TIMEOUT" \
		--interval 1 --controller-bin "$CONTROLLER_BIN" "$@" 2>"$WORK/await.err"
}

echo "== MCode acceptance matrix"
echo "   controller: $QUOTA_ROUTER_BASE_URL"
echo "   proxy:      $LITELLM_BASE_URL"
echo "   mcode:      $($MCODE_BIN --version 2>/dev/null || echo unknown)"
echo "   results:    $RESULT_FILE"

# The status of the controller, once: every leg that may spend a model reads
# it from here. A status that could not be read leaves an empty file behind,
# and the guard above refuses the run on an empty catalogue.
if ! python3 "$HTTP_HELPER" --url "${QUOTA_ROUTER_BASE_URL%/}/v1/status" \
	--token-env QUOTA_ROUTER_AUTH__TOKEN \
	--connect-timeout 2 --timeout 5 \
	--body-out "$STATUS_FILE" >/dev/null 2>&1; then
	: >"$STATUS_FILE"
fi

for alias in $ALIAS_LIST; do
	write_config "$alias"
done

# --- The agent legs -------------------------------------------------------
#
# These run MCode against the proxy directly: the alias is named by the
# operator, so the run bypasses the controller's policy on purpose. They
# measure what the model can do, not what the controller would choose.

for alias in $ALIAS_LIST; do
	# An alias that reaches a paid model is not run: the run would spend the
	# operator's subscription quota, and an acceptance run is not allowed to
	# do that without the operator's word.
	refusal=$(refusal_of "$alias")
	if [ -n "$refusal" ]; then
		result "agent-task-$alias" SKIPPED "$refusal"
		result "tool-execution-$alias" SKIPPED "$refusal"
		result "session-continuation-$alias" SKIPPED "$refusal"
		continue
	fi
	# A plain agent turn.
	if mcode_run "$alias" --cwd "$WORK" --max-steps 1 --timeout 120s \
		--output-format json "Reply with exactly: PONG" &&
		grep -q '"output":"PONG"' "$WORK/run.out"; then
		result "agent-task-$alias" PASS "streaming agent turn answered PONG"
	else
		result "agent-task-$alias" FAIL "no answer: $(error_class)"
	fi

	# A tool call: the agent writes a file and reports its size.
	rm -f "$WORK/hello.txt"
	if mcode_run "$alias" --cwd "$WORK" --permission full --max-steps 4 --timeout 180s \
		--output-format json "Write the text 'hello tool' into a file named hello.txt in the current directory, then reply with the number of bytes you wrote." &&
		[ -f "$WORK/hello.txt" ] && [ "$(wc -c <"$WORK/hello.txt")" = "10" ]; then
		result "tool-execution-$alias" PASS "the agent wrote hello.txt (10 bytes)"
	else
		result "tool-execution-$alias" FAIL "no file written: $(error_class)"
	fi

	# A second turn in the session the first turn created.
	session=$(sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p' "$WORK/run.out" | head -1)
	if [ -n "$session" ] &&
		mcode_run "$alias" --cwd "$WORK" --session "$session" --max-steps 1 --timeout 120s \
			--output-format json "Reply with exactly: PONG2" &&
		grep -q '"output":"PONG2"' "$WORK/run.out"; then
		result "session-continuation-$alias" PASS "the second turn answered in the same session"
	else
		result "session-continuation-$alias" FAIL "the second turn failed: $(error_class)"
	fi
done

# --- The failure legs -----------------------------------------------------

# A model the proxy does not serve: MCode must fail, not fall back to another
# model. The proxy's own rejection is recorded too, so the leg says what
# refused the alias and not only that the run ended badly.
write_config "no-such-alias" 2>/dev/null || true
cat >"$WORK/proxy-request.json" <<'JSON'
{"model":"no-such-alias","messages":[{"role":"user","content":"PONG"}],"max_tokens":8}
JSON
# The proxy's own refusal of the alias. The master key is not in the
# arguments of the request: the helper reads it from the environment.
set +e
python3 "$HTTP_HELPER" --url "${LITELLM_BASE_URL%/}/v1/chat/completions" --method POST \
	--data-file "$WORK/proxy-request.json" \
	--header "Content-Type: application/json" \
	--token-env LITELLM_MASTER_KEY \
	--connect-timeout 5 --timeout 60 \
	--body-out /dev/null --status-out "$WORK/proxy.status" >/dev/null 2>&1
set -e
proxy_status=$(cat "$WORK/proxy.status" 2>/dev/null || true)
# A request that never came back leaves no status behind: the leg then says
# the proxy refused nothing, which is not a pass.
proxy_status=${proxy_status:-0}
set +e
harness_run "$WORK/run.out" "$WORK/run.err" \
	"$MCODE_BIN" exec --config "$WORK/config-no-such-alias.yaml" \
	--model "custom_provider:litellm/no-such-alias" --cwd "$WORK" --max-steps 1 --timeout 60s \
	--output-format json "Reply with exactly: PONG"
unknown_code=$?
set -e
if [ "$unknown_code" -ne 0 ] && [ "$proxy_status" -ge 400 ] && [ "$proxy_status" -lt 500 ] &&
	! grep -q '"output":"PONG"' "$WORK/run.out"; then
	result "failure-unknown-model" PASS "the proxy refused the alias ($proxy_status) and the run failed without an answer (exit $unknown_code): $(error_class)"
else
	result "failure-unknown-model" FAIL "exit $unknown_code, proxy status $proxy_status"
fi

# --- The controller legs --------------------------------------------------
#
# The launcher is the integration: it asks the controller for one route and
# hands MCode the alias the controller returned.

for alias in $ALIAS_LIST; do
	refusal=$(refusal_of "$alias")
	if [ -n "$refusal" ]; then
		result "controller-route-$alias" SKIPPED "$refusal"
		continue
	fi
	set +e
	harness_run "$WORK/launch.out" "$WORK/launch.err" "$LAUNCHER" --alias "$alias" --cwd "$WORK" \
		--max-steps 1 --timeout 120s \
		--output-format json "Reply with exactly: PONG"
	code=$?
	set -e
	case "$alias" in
	fast)
		if [ "$code" -eq 0 ] && grep -q '"output":"PONG"' "$WORK/launch.out"; then
			result "controller-route-$alias" PASS "the controller's route ran on MCode"
		else
			result "controller-route-$alias" FAIL "exit $code: $(head -1 "$WORK/launch.err")"
		fi
		;;
	*)
		# Command Code's quota is UNKNOWN with the reason
		# UNSUPPORTED_NO_DOCUMENTED_QUOTA_API, which the operator's opt-in
		# accepts. Its health is observed separately, by the documented model
		# listing, so the provider is routable when the probe answers and
		# excluded when it does not: a provider nobody probed, or one whose
		# probe failed, is never routed to.
		#
		# The three answers are distinct on purpose: a route that ran is a
		# pass, no route is a gap (the provider was excluded, and the row
		# says with which state), and anything else is a failure.
		if [ "$code" -eq 0 ] && grep -q '"output":"PONG"' "$WORK/launch.out"; then
			result "controller-route-$alias" PASS "the controller's route ran on MCode"
		elif [ "$code" -eq 3 ]; then
			result "controller-route-$alias" GAP "the controller has no route for $alias: $(head -1 "$WORK/launch.err"): $(provider_states)"
		else
			result "controller-route-$alias" FAIL "exit $code: $(head -1 "$WORK/launch.err")"
		fi
		;;
	esac
done

# The correlation: the run the launcher drove must be on record with the
# decision that routed it.
#
# The alias is the one the accounting legs use, so it carries the same guard:
# a run that reaches a paid model is not made.
FAST_REFUSAL=$(refusal_of fast)
if [ -n "$FAST_REFUSAL" ]; then
	result "correlation-decision-id" SKIPPED "$FAST_REFUSAL"
else
set +e
harness_run "$WORK/launch.out" "$WORK/launch.err" "$LAUNCHER" --alias fast --cwd "$WORK" \
	--max-steps 1 --timeout 120s \
	--output-format json "Reply with exactly: PONG"
code=$?
set -e
decision=$(sed -n 's/.*decision_id=\([^ ]*\).*/\1/p' "$WORK/launch.out" | head -1)
# The row of the run is identified by the decision that routed it: the row of
# any other request says nothing about this one. The wait is bounded, and a
# wait that gave up says what it saw.
rows=0
diagnostics=""
if [ -n "$decision" ] && [ "$decision" != "none" ]; then
	rows=$(usage_await --decision "$decision" || echo 0)
	[ "$rows" -gt 0 ] || diagnostics=$(cat "$WORK/await.err" 2>/dev/null || true)
fi
if [ "$code" -eq 0 ] && [ -n "$decision" ] && [ "$decision" != "none" ] && [ "$rows" -gt 0 ]; then
	result "correlation-decision-id" PASS "the usage row names the decision $decision"
else
	result "correlation-decision-id" FAIL "exit $code, decision '$decision', $rows rows${diagnostics:+: $diagnostics}"
fi
fi

# The session identity: one id for both sides.
#
# The first run creates the MCode session; the launcher is invocation-scoped
# there, because no session was named yet. The next two name it: the launcher
# hands the id to MCode, which resumes that session, and to the controller,
# which pins the route to it. So both runs use one controller session id and
# one model - and the model is the one the controller chose, not one the
# caller named.
# The route is the one the controller picks, so every model of the catalogue
# has to be one this run may spend.
DEFAULT_REFUSAL=$(default_route_refusal)
if [ -n "$DEFAULT_REFUSAL" ]; then
	result "session-resume" SKIPPED "$DEFAULT_REFUSAL"
else
	set +e
	harness_run "$WORK/session1.out" "$WORK/session1.err" "$LAUNCHER" --cwd "$WORK" --max-steps 1 \
		--timeout 120s \
		--output-format json "Reply with exactly: PONG"
	first_code=$?
	set -e
	session=$(sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p' "$WORK/session1.out" | head -1)
	first_scope=$(sed -n 's/.*scope=\([^ ]*\).*/\1/p' "$WORK/session1.out" | head -1)
	if [ "$first_code" -ne 0 ] || [ -z "$session" ]; then
		result "session-resume" FAIL "the first run named no MCode session (exit $first_code): $(error_class "$WORK/session1.err")"
	else
		set +e
		harness_run "$WORK/session2.out" "$WORK/session2.err" "$LAUNCHER" --session "$session" --cwd "$WORK" \
			--max-steps 1 --timeout 120s \
			--output-format json "Reply with exactly: PONG2"
		second_code=$?
		harness_run "$WORK/session3.out" "$WORK/session3.err" "$LAUNCHER" --session "$session" --cwd "$WORK" \
			--max-steps 1 --timeout 120s \
			--output-format json "Reply with exactly: PONG3"
		third_code=$?
		set -e
		second_session=$(sed -n 's/.*session=\([^ ]*\).*/\1/p' "$WORK/session2.out" | head -1)
		second_route=$(sed -n 's/.*route=\([^ ]*\).*/\1/p' "$WORK/session2.out" | head -1)
		third_session=$(sed -n 's/.*session=\([^ ]*\).*/\1/p' "$WORK/session3.out" | head -1)
		third_route=$(sed -n 's/.*route=\([^ ]*\).*/\1/p' "$WORK/session3.out" | head -1)
		second_mcode=$(sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p' "$WORK/session2.out" | head -1)
		third_mcode=$(sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p' "$WORK/session3.out" | head -1)
		if [ "$second_code" -ne 0 ] || [ "$third_code" -ne 0 ]; then
			result "session-resume" FAIL "a resumed run failed (exit $second_code, exit $third_code): $(error_class "$WORK/session2.err")"
		elif [ "$first_scope" != "invocation" ]; then
			result "session-resume" FAIL "a run without a named session claimed the scope '$first_scope'"
		elif [ "$second_session" != "$session" ] || [ "$third_session" != "$session" ]; then
			result "session-resume" FAIL "the controller session id was not the MCode session id ($second_session, $third_session, expected $session)"
		elif [ "$second_mcode" != "$session" ] || [ "$third_mcode" != "$session" ]; then
			result "session-resume" FAIL "MCode did not resume the session ($second_mcode, $third_mcode, expected $session)"
		elif [ -z "$second_route" ] || [ "$second_route" != "$third_route" ]; then
			result "session-resume" FAIL "the resumed runs chose different models ($second_route, $third_route)"
		else
			result "session-resume" PASS "both resumed runs used the controller session $session and the model $second_route"
		fi
	fi
fi

# The controller is unreachable: the launcher must refuse to run.
set +e
QUOTA_ROUTER_BASE_URL="http://127.0.0.1:1"
export QUOTA_ROUTER_BASE_URL
harness_run "$WORK/launch.out" "$WORK/launch.err" "$LAUNCHER" --alias fast --cwd "$WORK" \
	--max-steps 1 --timeout 30s "Reply with exactly: PONG"
code=$?
QUOTA_ROUTER_BASE_URL="$BASE_URL"
export QUOTA_ROUTER_BASE_URL
set -e
if [ "$code" -eq 4 ]; then
	result "controller-outage" PASS "the launcher refused to run: $(head -1 "$WORK/launch.err")"
else
	result "controller-outage" FAIL "exit $code: $(head -1 "$WORK/launch.err")"
fi

# The controller answers with something that is not a decision.
cat >"$WORK/stub.py" <<'PY'
import http.server

class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = b"not a decision"
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

http.server.HTTPServer(("127.0.0.1", 18099), Handler).serve_forever()
PY
STUB_PORT=${STUB_PORT:-18097}
sed -i "s/18099/$STUB_PORT/" "$WORK/stub.py"
harness_start "$WORK/stub.out" "$WORK/stub.err" python3 "$WORK/stub.py"
stub=$HARNESS_PID
# The stub is a child of this script: a signal must take it with it.
i=0
while [ $i -lt 20 ]; do
	curl -fsS --connect-timeout 2 --max-time 5 -o /dev/null \
		"http://127.0.0.1:$STUB_PORT/" 2>/dev/null && break
	i=$((i + 1))
	sleep 1
done
set +e
QUOTA_ROUTER_BASE_URL="http://127.0.0.1:$STUB_PORT"
export QUOTA_ROUTER_BASE_URL
harness_run "$WORK/launch.out" "$WORK/launch.err" "$LAUNCHER" --alias fast --cwd "$WORK" \
	--max-steps 1 --timeout 30s "Reply with exactly: PONG"
code=$?
QUOTA_ROUTER_BASE_URL="$BASE_URL"
export QUOTA_ROUTER_BASE_URL
set -e
harness_kill "$stub" ||
	echo "the stub server could not be ended (pid/pgid: ${HARNESS_UNSTOPPED:-})" >&2
if [ "$code" -eq 5 ]; then
	result "controller-malformed" PASS "the launcher refused a malformed decision"
else
	result "controller-malformed" FAIL "exit $code: $(head -1 "$WORK/launch.err")"
fi

# --- The accounting legs --------------------------------------------------

# One request, one usage row.
#
# The run goes through the launcher, so the row is identified by the decision
# that routed it. A count of the whole database would be a count of everybody's
# rows, and a request of another client would change it.
# The run spends the alias the legs name, and the rows come from the
# controller's own database - so both guards apply here.
if [ -n "$FAST_REFUSAL" ]; then
	result "accounting-one-row" SKIPPED "$FAST_REFUSAL"
	result "accounting-last-rows" SKIPPED "$FAST_REFUSAL"
elif [ -z "$CONTAINER_ID" ]; then
	result "accounting-one-row" SKIPPED "$CONTAINER_REFUSAL"
	result "accounting-last-rows" SKIPPED "$CONTAINER_REFUSAL"
else
	set +e
	harness_run "$WORK/run.out" "$WORK/run.err" "$LAUNCHER" --alias fast --cwd "$WORK" --max-steps 1 \
		--timeout 120s --output-format json \
		"Reply with exactly: PONG"
	code=$?
	set -e
	decision=$(sed -n 's/.*decision_id=\([^ ]*\).*/\1/p' "$WORK/run.out" | head -1)
	rows=0
	diagnostics=""
	if [ "$code" -eq 0 ] && [ -n "$decision" ] && [ "$decision" != "none" ]; then
		rows=$(usage_await --decision "$decision" || echo 0)
		[ "$rows" -gt 0 ] || diagnostics=$(cat "$WORK/await.err" 2>/dev/null || true)
	fi
	if [ "$code" -ne 0 ]; then
		result "accounting-one-row" FAIL "the run failed: $(error_class)"
	elif [ "$rows" -ne 1 ]; then
		result "accounting-one-row" FAIL "the request produced $rows usage row(s) that name the decision $decision${diagnostics:+: $diagnostics}"
	else
		result "accounting-one-row" PASS "the request produced exactly one usage row (decision $decision)"
	fi
	result "accounting-last-rows" INFO "$(usage_tail | head -1)"
fi

# --- The cancellation and recovery legs -----------------------------------

# The legs need the controller's database, so they need the container the
# ownership check accepted - and the model they spend has to be one the run may
# spend. A leg that cannot run is skipped, never passed.
if [ -z "$CONTAINER_ID" ]; then
	result "cancellation" SKIPPED "$CONTAINER_REFUSAL"
	result "controller-down-inference" SKIPPED "$CONTAINER_REFUSAL"
	result "recovery" SKIPPED "$CONTAINER_REFUSAL"
elif [ -n "$FAST_REFUSAL" ]; then
	result "cancellation" SKIPPED "$FAST_REFUSAL"
	result "controller-down-inference" SKIPPED "$FAST_REFUSAL"
	result "recovery" SKIPPED "$FAST_REFUSAL"
else
	# Cancellation: a running agent is interrupted. The process must end
	# because of the signal, and the interrupted request must not be counted
	# as a finished one.
	before=$(usage_rows)
	before_id=$(usage_max_id)
	set +e
	harness_start "$WORK/run.out" "$WORK/run.err" \
		"$MCODE_BIN" exec --config "$WORK/config-fast.yaml" --model custom_provider:litellm/fast \
		--cwd "$WORK" --permission full --max-steps 6 --timeout 300s \
		"Write the numbers 1 to 400, one per line, into numbers.txt, then reply with how many lines you wrote."
	run=$HARNESS_PID
	# The run is a child of this script: a signal must take it with it.
	sleep 5
	kill -INT "$run" 2>/dev/null
	harness_wait "$run"
	code=$?
	set -e
	after=$(usage_rows)
	successes=-1
	arrived=""
	if [ "$before_id" -ge 0 ]; then
		# The row of the interrupted request is posted in the background, so
		# the check waits for it: a row that arrives after the check would
		# make a request that was never finished read as one that was.
		if usage_await --after-id "$before_id" --model fast --source litellm.proxy >/dev/null; then
			arrived="the usage row of the interrupted request arrived"
		else
			arrived="no usage row of the interrupted request arrived"
		fi
		successes=$(usage_success_rows_after_model "$before_id" fast)
	fi
	if [ "$code" -eq 0 ]; then
		# The run was over before the signal arrived: nothing was cancelled,
		# so the leg proves nothing.
		result "cancellation" FAIL "the run finished before the signal (exit 0), usage rows $before -> $after"
	elif [ "$code" -ne 130 ]; then
		result "cancellation" FAIL "the interrupted run ended with exit $code: $(error_class)"
	elif [ "$successes" -lt 0 ]; then
		result "cancellation" FAIL "the interrupted run ended with exit 130, but the usage rows are not readable"
	elif [ "$successes" -ne 0 ]; then
		result "cancellation" FAIL "the interrupted request was counted as $successes finished request(s)"
	else
		result "cancellation" PASS "the interrupted run ended with exit 130, usage rows $before -> $after, no finished request, $arrived"
	fi

	# Recovery: with the controller down the proxy still serves the model, and
	# the usage report is refused instead of lost silently. With the
	# controller up again the next request is on record.
	#
	# The container is only stopped when it is the acceptance controller: its
	# name comes from the environment, and a wrong name must not be able to
	# stop the operator's deployment (issue #124).
	#
	# The container was checked when this run started, and the helper checks
	# the compose labels of that very id again before it stops it: a name is
	# not an identity, so a container that took the name in the meantime is not
	# stopped, and then nothing is stopped at all (issue #127).
	if ! python3 "$CONTAINER_HELPER" running --id "$CONTAINER_ID" >"$WORK/running.txt" 2>&1; then
		result "controller-down-inference" SKIPPED "the controller container is not running"
		result "recovery" SKIPPED "the controller container is not running"
	else
		# The flag goes up before the stop, so a signal that lands while the
		# stop is still running still leaves the container to restore.
		CONTROLLER_STOPPED=1
		# The stop is done by the id the check named, and the helper reads the
		# compose labels of that very id again: a container that took the name
		# in the meantime is not stopped, and then nothing is stopped at all.
		if ! python3 "$CONTAINER_HELPER" stop --id "$CONTAINER_ID" >"$WORK/stop.txt" 2>&1; then
			stop_reason=$(head -1 "$WORK/stop.txt")
			[ -n "$stop_reason" ] || stop_reason="the container $CONTAINER_ID was not stopped"
			# The helper refused to stop it, but the container may still be
			# stopped, so it is started again by its id.
			restore_controller || true
			result "controller-down-inference" SKIPPED "$stop_reason"
			result "recovery" SKIPPED "$stop_reason"
		else
			set +e
			mcode_run "fast" --cwd "$WORK" --max-steps 1 --timeout 120s --output-format json \
				"Reply with exactly: PONG"
			offline_code=$?
			set -e
			if [ "$offline_code" -eq 0 ]; then
				result "controller-down-inference" PASS "the proxy served the model while the controller was down"
			else
				result "controller-down-inference" FAIL "the run failed with the controller down: $(error_class)"
			fi
			if restore_controller; then
				sleep 5
				# The run goes through the launcher, so the row is identified by
				# the decision that routed it and not by a count of everybody's
				# rows.
				set +e
				harness_run "$WORK/run.out" "$WORK/run.err" "$LAUNCHER" --alias fast --cwd "$WORK" \
					--max-steps 1 --timeout 120s --output-format json \
					"Reply with exactly: PONG"
				code=$?
				set -e
				decision=$(sed -n 's/.*decision_id=\([^ ]*\).*/\1/p' "$WORK/run.out" | head -1)
				rows=0
				diagnostics=""
				if [ "$code" -eq 0 ] && [ -n "$decision" ] && [ "$decision" != "none" ]; then
					rows=$(usage_await --decision "$decision" || echo 0)
					[ "$rows" -gt 0 ] || diagnostics=$(cat "$WORK/await.err" 2>/dev/null || true)
				fi
				if [ "$rows" -eq 1 ]; then
					result "recovery" PASS "the usage report reached the controller again"
				else
					result "recovery" FAIL "the request produced $rows usage row(s)${diagnostics:+: $diagnostics}: $(head -1 "$WORK/run.err")"
				fi
			else
				result "recovery" FAIL "the controller container could not be started again"
			fi
		fi
	fi
fi

echo
echo "== results: $RESULT_FILE"
# The cleanup runs before the verdict, not after it: a controller that could
# not be started again is a failure of the run, and the run has to fail
# because of it. The cleanup is idempotent, so the trap that ends the script
# finds the work already done.
matrix_cleanup
set +e
matrix_verdict
verdict=$?
set -e
exit "$verdict"
