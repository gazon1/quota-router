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
	harness_kill_all || true
	if ! restore_controller; then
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

# matrix_traps: the handlers of the signals and of the end of the run.
matrix_traps() {
	trap 'matrix_cleanup; exit 130' INT
	trap 'matrix_cleanup; exit 143' TERM
	trap matrix_cleanup EXIT
}
