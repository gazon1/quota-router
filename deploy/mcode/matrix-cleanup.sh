# shellcheck shell=sh
# The cleanup of the acceptance matrix.
#
# The children go first. A signal arrives while the operator has already asked
# for the run to stop: the agent must not keep making tool calls through the
# proxy while the container is being restored. So the children are ended first,
# then the controller is started again, and only then the temporary files go.
#
# The cleanup is idempotent: the signal handler and the EXIT trap both call it,
# and only the first one does the work.
#
# A cleanup that could not end the children is not a silent success: the groups
# that survived are named, and the restore of the controller is reported as
# the thing that happened while they were still running.
#
# The matrix provides what the cleanup needs: the function that starts the
# controller again (restore_controller) and the function that writes a result
# (result). A signal that arrives very early may find neither of them, and
# then the failure is only written to the error output.
#
# The file is a library: the matrix sources it, and the tests drive it.

# matrix_cleanup: everything the matrix leaves behind.
matrix_cleanup() {
	if [ "${MATRIX_CLEANED:-0}" = "1" ]; then
		return 0
	fi
	MATRIX_CLEANED=1
	# The children first: an agent that keeps running would keep calling
	# tools through the proxy while the controller is being restored.
	matrix_cleanup_unstopped=""
	if ! harness_kill_all; then
		matrix_cleanup_unstopped=$(printf '%s' "${HARNESS_UNSTOPPED:-}" | sed -e 's/^ *//')
	fi
	matrix_cleanup_restored=1
	if ! restore_controller; then
		matrix_cleanup_restored=0
	fi
	if [ -n "$matrix_cleanup_unstopped" ]; then
		# The children are still running. The controller is restored anyway -
		# a controller that stays stopped is worse than a child that runs on
		# - but the run has to say so: the groups that survived are named,
		# and the operator is told that the restore happened while they were
		# still running.
		if [ "$matrix_cleanup_restored" = "1" ]; then
			matrix_cleanup_detail="the child groups could not be ended (pid/pgid: $matrix_cleanup_unstopped); the controller was restored while they were still running"
		else
			matrix_cleanup_detail="the child groups could not be ended (pid/pgid: $matrix_cleanup_unstopped); the controller could not be restored either"
		fi
		if command -v result >/dev/null 2>&1 && [ -n "${RESULT_FILE:-}" ]; then
			result "children-cleanup" FAIL "$matrix_cleanup_detail"
		else
			echo "$matrix_cleanup_detail" >&2
		fi
	fi
	if [ "$matrix_cleanup_restored" = "0" ]; then
		# The controller stayed stopped. The run keeps its own exit code - a
		# signal that ended it still ends it with 130 or 143 - but the
		# failure is on record, so the operator sees it.
		if command -v result >/dev/null 2>&1 && [ -n "${RESULT_FILE:-}" ]; then
			result "controller-restore" FAIL \
				"the controller container could not be started again"
		else
			echo "the controller container could not be started again" >&2
		fi
	fi
	rm -rf "${WORK:-}"
	return 0
}

# matrix_verdict: the exit code of the run, from the results it wrote.
#
# A run that failed is not a successful run. A leg that failed says the
# product did not do what the operator needs, and a gap says the run covered
# less than it was asked to cover. Both are non-zero, and the code says which
# one it was:
#
#   0  every leg passed, was skipped or informed - the run is complete
#   1  a leg failed
#   3  no leg failed, but the run left a gap in the coverage
#
# The verdict is read after the cleanup, because the cleanup writes a result
# of its own: a controller that could not be started again is a failure of the
# run, and the run has to fail because of it.
#
# A signal keeps its own code: the run that a signal ended is 130 or 143,
# whatever the results say.
matrix_verdict() {
	if [ -z "${RESULT_FILE:-}" ] || [ ! -f "$RESULT_FILE" ]; then
		return 0
	fi
	python3 - "$RESULT_FILE" <<'PY'
import collections, json, sys

counts = collections.Counter()
with open(sys.argv[1], encoding="utf-8") as handle:
    for line in handle:
        line = line.strip()
        if line:
            counts[json.loads(line)["status"]] += 1
for status, count in sorted(counts.items()):
    print("%6d %s" % (count, status))
if counts["FAIL"]:
    sys.exit(1)
if counts["GAP"]:
    sys.exit(3)
PY
}

# matrix_traps: the handlers of the signals and of the end of the run.
matrix_traps() {
	trap 'matrix_cleanup; exit 130' INT
	trap 'matrix_cleanup; exit 143' TERM
	trap matrix_cleanup EXIT
}
