"""The cleanup of the acceptance matrix.

A signal reaches the matrix while a run is in flight: the operator has already
asked for the test to stop, so the agent must not keep calling tools through
the proxy while the container is being restored. The cleanup therefore ends the
children first and starts the controller again afterwards.

The cleanup is a library of its own, so these tests drive it directly: they
start a child that keeps running, let a signal arrive and watch what the
cleanup does and in which order.

The controller that stayed stopped has to be visible afterwards, and the exit
code of the run must stay the one that says which signal it was.
"""
import json
import os
import signal
import subprocess
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HARNESS = os.path.join(REPO, "deploy", "mcode", "harness.sh")
CLEANUP = os.path.join(REPO, "deploy", "mcode", "matrix-cleanup.sh")
MATRIX = os.path.join(REPO, "deploy", "mcode", "acceptance-matrix.sh")

# The script the tests drive. It does what the matrix does: it starts a child
# that keeps running, it waits, and a signal ends the run.
#
# The restore of the controller is slow and it looks at the child before it
# starts: what it sees tells the test whether the child was ended before the
# restore began.
SCRIPT = '''#!/bin/sh
. "$1"
. "$2"
WORK=$3
MARKER=$4
CHILD_FILE=$5
RESULT_FILE=$6

child_running() {
	[ -n "$1" ] || return 1
	[ -r "/proc/$1/stat" ] || return 1
	state=$(sed -e 's/^.*) //' "/proc/$1/stat" | cut -d' ' -f1)
	[ "$state" != "Z" ]
}

result() {
	echo "result $1 $2 $3" >>"$MARKER"
}

restore_controller() {
	# The restore of a container takes a while.
	sleep 1
	{
		echo "restore"
		if child_running "$(cat "$CHILD_FILE" 2>/dev/null)"; then
			echo "child-alive"
		else
			echo "child-gone"
		fi
	} >>"$MARKER"
	# The controller stays stopped.
	return 1
}

mkdir -p "$WORK"
harness_start "$WORK/child.out" "$WORK/child.err" sleep 300
echo "$HARNESS_PID" >"$CHILD_FILE"
matrix_traps
while true; do
	sleep 1
done
'''


# The script that reads a verdict: it writes one result and then asks the
# library what the run of that result is worth. The restore of the controller
# fails when the script is told to, so the run can be a failure of its own.
VERDICT_SCRIPT = r'''#!/bin/sh
. "$1"
WORK=$2
RESULT_FILE=$3
STATUS=$4
FAIL_RESTORE=$5

result() {
	printf '{"leg": "%s", "status": "%s", "detail": "%s"}\n' "$1" "$2" "$3" >>"$RESULT_FILE"
}

harness_kill_all() {
	return 0
}

restore_controller() {
	[ "$FAIL_RESTORE" = "1" ] && return 1
	return 0
}

mkdir -p "$WORK"
result "leg-one" "$STATUS" "the leg did what it expected"
matrix_cleanup
matrix_verdict
exit $?
'''


# The script that waits for a signal: the restore of the controller fails, so
# the run ends with a failure of its own and with the code of the signal.
SIGNAL_SCRIPT = r'''#!/bin/sh
. "$1"
WORK=$2
RESULT_FILE=$3

result() {
	printf '{"leg": "%s", "status": "%s", "detail": "%s"}\n' "$1" "$2" "$3" >>"$RESULT_FILE"
}

harness_kill_all() {
	return 0
}

restore_controller() {
	return 1
}

mkdir -p "$WORK"
result "leg-one" PASS "the leg did what it expected"
matrix_traps
while true; do
	sleep 1
done
'''


# The script that cleans up with children that cannot be ended: the cleanup
# has to name the groups that survived and say that the controller was
# restored while they were still running.
UNSTOPPED_SCRIPT = r'''#!/bin/sh
. "$1"
WORK=$2
RESULT_FILE=$3
MARKER=$4

harness_kill_all() {
	HARNESS_UNSTOPPED="1234/1234 5678/5678"
	return 1
}

restore_controller() {
	echo restored >>"$MARKER"
	return 0
}

result() {
	printf '{"leg": "%s", "status": "%s", "detail": "%s"}\n' "$1" "$2" "$3" >>"$RESULT_FILE"
}

mkdir -p "$WORK"
matrix_cleanup
matrix_verdict
exit $?
'''


def running(pid):
    """Whether the process runs. A dead child is a zombie until it is reaped."""
    try:
        with open("/proc/%d/stat" % int(pid), encoding="utf-8") as handle:
            fields = handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return False
    return fields[0] != "Z"


class MatrixCleanupTest(unittest.TestCase):
    """The children go first, and a failed restore stays on record."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.script = os.path.join(self.directory.name, "case.sh")
        with open(self.script, "w", encoding="utf-8") as handle:
            handle.write(SCRIPT)
        os.chmod(self.script, 0o755)
        self.work = os.path.join(self.directory.name, "work")
        self.marker = os.path.join(self.directory.name, "marker")
        self.child_file = os.path.join(self.directory.name, "child")
        self.result_file = os.path.join(self.directory.name, "results.jsonl")

    def start(self):
        process = subprocess.Popen(
            [
                self.script,
                HARNESS,
                CLEANUP,
                self.work,
                self.marker,
                self.child_file,
                self.result_file,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(self.stop, process)
        return process

    def stop(self, process):
        if process.poll() is None:
            process.kill()
            process.wait(timeout=30)
        for stream in (process.stdout, process.stderr):
            if stream is not None:
                stream.close()

    def wait_for(self, path, seconds=15):
        """The content of a file the script writes, or None."""
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            if os.path.exists(path):
                with open(path, encoding="utf-8") as handle:
                    text = handle.read().strip()
                if text:
                    return text
            time.sleep(0.1)
        return None

    def marker_lines(self):
        if not os.path.exists(self.marker):
            return []
        with open(self.marker, encoding="utf-8") as handle:
            return [line.strip() for line in handle if line.strip()]

    def signal_the_run(self, number):
        process = self.start()
        child = self.wait_for(self.child_file)
        self.assertIsNotNone(child, "the script never named its child")
        self.assertTrue(running(int(child)), "the child is not running")
        process.send_signal(number)
        try:
            process.wait(timeout=60)
        except subprocess.TimeoutExpired:
            self.fail("the signal did not end the run")
        return process, int(child)

    def test_the_child_is_ended_before_the_controller_is_restored(self):
        process, child = self.signal_the_run(signal.SIGINT)
        self.assertEqual(process.returncode, 130)
        lines = self.marker_lines()
        self.assertIn("restore", lines, "the controller was never restored")
        self.assertIn(
            "child-gone",
            lines,
            "the child was still running when the controller was restored: %s" % lines,
        )
        self.assertFalse(running(child), "the child outlived the run")

    def test_a_termination_keeps_its_own_exit_code(self):
        process, _ = self.signal_the_run(signal.SIGTERM)
        self.assertEqual(process.returncode, 143)

    def test_a_failed_restore_stays_on_record(self):
        process, _ = self.signal_the_run(signal.SIGINT)
        self.assertEqual(process.returncode, 130)
        rows = [line for line in self.marker_lines() if line.startswith("result ")]
        self.assertTrue(
            any("controller-restore" in row and "FAIL" in row for row in rows),
            "the failed restore is not on record: %s" % rows,
        )


class MatrixChildrenCleanupTest(unittest.TestCase):
    """A cleanup that could not end the children is on record."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.script = os.path.join(self.directory.name, "unstopped.sh")
        with open(self.script, "w", encoding="utf-8") as handle:
            handle.write(UNSTOPPED_SCRIPT)
        os.chmod(self.script, 0o755)
        self.work = os.path.join(self.directory.name, "work")
        self.result_file = os.path.join(self.directory.name, "results.jsonl")
        self.marker = os.path.join(self.directory.name, "marker")

    def run_the_cleanup(self):
        return subprocess.run(
            [self.script, CLEANUP, self.work, self.result_file, self.marker],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=60,
        )

    def rows(self):
        if not os.path.exists(self.result_file):
            return []
        with open(self.result_file, encoding="utf-8") as handle:
            return [json.loads(line) for line in handle if line.strip()]

    def test_the_groups_that_survived_are_named_and_the_run_fails(self):
        process = self.run_the_cleanup()
        rows = self.rows()
        failures = [row for row in rows if row["leg"] == "children-cleanup"]
        self.assertTrue(failures, "the children that survived are not on record: %s" % rows)
        self.assertEqual(failures[0]["status"], "FAIL")
        self.assertNotEqual(process.returncode, 0, "the run passed with children running")

    def test_the_failure_names_the_pid_and_the_group(self):
        self.run_the_cleanup()
        detail = [row for row in self.rows() if row["leg"] == "children-cleanup"][0]["detail"]
        self.assertIn("1234/1234", detail, "the pid and the group are not named: %s" % detail)
        self.assertIn("5678/5678", detail, "the pid and the group are not named: %s" % detail)

    def test_the_failure_says_that_the_controller_was_restored_afterwards(self):
        self.run_the_cleanup()
        detail = [row for row in self.rows() if row["leg"] == "children-cleanup"][0]["detail"]
        self.assertIn("restored", detail, "the restore is not reported: %s" % detail)
        self.assertTrue(
            os.path.exists(self.marker), "the controller was not restored at all"
        )


class MatrixContractTest(unittest.TestCase):
    """The matrix uses the cleanup of the library."""

    def test_the_matrix_sources_the_cleanup(self):
        with open(MATRIX, encoding="utf-8") as handle:
            text = handle.read()
        self.assertIn("matrix-cleanup.sh", text)
        self.assertIn("matrix_traps", text)

    def test_the_harness_is_loaded_before_the_container_is_stopped(self):
        # The grace of the harness is checked where the harness is loaded, so
        # a grace that cannot bound the wait stops the run before the
        # controller is touched.
        with open(MATRIX, encoding="utf-8") as handle:
            text = handle.read()
        self.assertLess(
            text.index('. "$REPO/deploy/mcode/harness.sh"'),
            text.index('"$CONTAINER_HELPER" stop'),
            "the container is stopped before the harness is loaded",
        )

    def test_the_cleanup_ends_the_children_before_the_controller(self):
        with open(CLEANUP, encoding="utf-8") as handle:
            text = handle.read()
        body = text[text.index("matrix_cleanup() {"):]
        children = body.index("harness_kill_all")
        restore = body.index("restore_controller")
        files = body.index('rm -rf "${WORK:-}"')
        self.assertLess(children, restore, "the controller is restored before the children end")
        self.assertLess(restore, files, "the temporary files go before the controller is restored")

    def test_the_matrix_cleans_up_before_it_asks_for_the_verdict(self):
        # The cleanup writes a result of its own - a controller that stayed
        # stopped - so the verdict has to be read after it.
        with open(MATRIX, encoding="utf-8") as handle:
            text = handle.read()
        cleanup = text.rindex("matrix_cleanup")
        verdict = text.rindex("matrix_verdict")
        self.assertLess(cleanup, verdict, "the verdict is read before the cleanup")
        self.assertIn('exit "$verdict"', text, "the run does not end with the verdict")


class MatrixVerdictTest(unittest.TestCase):
    """The exit code of the run is the verdict of its results.

    A run that failed is not a successful run: a leg that failed and a
    controller that stayed stopped both have to be visible in the exit code,
    and a signal keeps the code that says which signal it was.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.script = os.path.join(self.directory.name, "verdict.sh")
        with open(self.script, "w", encoding="utf-8") as handle:
            handle.write(VERDICT_SCRIPT)
        os.chmod(self.script, 0o755)
        self.work = os.path.join(self.directory.name, "work")
        self.result_file = os.path.join(self.directory.name, "results.jsonl")

    def run_the_matrix(self, status="PASS", fail_restore="0"):
        process = subprocess.run(
            [
                self.script,
                CLEANUP,
                self.work,
                self.result_file,
                status,
                fail_restore,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=60,
        )
        return process

    def rows(self):
        if not os.path.exists(self.result_file):
            return []
        with open(self.result_file, encoding="utf-8") as handle:
            return [json.loads(line) for line in handle if line.strip()]

    def test_a_run_that_passed_ends_with_zero(self):
        process = self.run_the_matrix("PASS")
        self.assertEqual(process.returncode, 0, process.stderr)

    def test_a_failed_leg_ends_the_run_with_a_failure(self):
        process = self.run_the_matrix("FAIL")
        self.assertNotEqual(process.returncode, 0)

    def test_a_gap_leaves_the_run_incomplete(self):
        # A gap is not a failure of the product, but the run covered less than
        # it was asked to cover, so it is not a complete run either.
        process = self.run_the_matrix("GAP")
        self.assertEqual(process.returncode, 3)

    def test_a_controller_that_stayed_stopped_fails_the_run(self):
        process = self.run_the_matrix("PASS", "1")
        self.assertNotEqual(process.returncode, 0)
        self.assertTrue(
            any(
                row["leg"] == "controller-restore" and row["status"] == "FAIL"
                for row in self.rows()
            ),
            "the controller that stayed stopped is not on record: %s" % self.rows(),
        )

    def test_a_signal_keeps_its_own_code_even_when_the_restore_fails(self):
        script = os.path.join(self.directory.name, "signal.sh")
        with open(script, "w", encoding="utf-8") as handle:
            handle.write(SIGNAL_SCRIPT)
        os.chmod(script, 0o755)
        process = subprocess.Popen(
            [script, CLEANUP, self.work, self.result_file],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(process.kill)
        self.addCleanup(process.stdout.close)
        self.addCleanup(process.stderr.close)
        time.sleep(2)
        process.send_signal(signal.SIGTERM)
        try:
            process.wait(timeout=60)
        except subprocess.TimeoutExpired:
            self.fail("the signal did not end the run")
        self.assertEqual(process.returncode, 143)
        self.assertTrue(
            any(
                row["leg"] == "controller-restore" and row["status"] == "FAIL"
                for row in self.rows()
            ),
            "the controller that stayed stopped is not on record: %s" % self.rows(),
        )


if __name__ == "__main__":
    unittest.main()
