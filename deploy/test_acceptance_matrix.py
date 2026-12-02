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


class MatrixContractTest(unittest.TestCase):
    """The matrix uses the cleanup of the library."""

    def test_the_matrix_sources_the_cleanup(self):
        with open(MATRIX, encoding="utf-8") as handle:
            text = handle.read()
        self.assertIn("matrix-cleanup.sh", text)
        self.assertIn("matrix_traps", text)

    def test_the_cleanup_ends_the_children_before_the_controller(self):
        with open(CLEANUP, encoding="utf-8") as handle:
            text = handle.read()
        body = text[text.index("matrix_cleanup() {"):]
        children = body.index("harness_kill_all")
        restore = body.index("restore_controller")
        files = body.index('rm -rf "${WORK:-}"')
        self.assertLess(children, restore, "the controller is restored before the children end")
        self.assertLess(restore, files, "the temporary files go before the controller is restored")


if __name__ == "__main__":
    unittest.main()
