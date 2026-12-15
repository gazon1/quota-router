"""The children of the acceptance harness.

The matrix runs MCode and the launcher as children of its own shell. A shell
that waits for a foreground command cannot run its trap until that command is
over, so an interrupted matrix would keep running and the controller would stay
stopped. Every child therefore runs in the background, leads a process group of
its own and is waited for - and a signal takes it with it.

These tests drive the harness library the way the matrix drives it: a script
that starts a child, is interrupted, and has to restore the controller and end
every process it started - the child and the child's own children.

What the harness owns: every child it starts, until the child is gone. What
it ends: the whole process group the child leads, so a tool call the child
started goes with it. What a cancel of the harness does: the child does not
get the signal for free - it leads a group of its own, so a signal that
reaches the harness does not reach the child - and the harness ends the group
itself before it restores the controller.
"""
import os
import signal
import subprocess
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HARNESS = os.path.join(REPO, "deploy", "mcode", "harness.sh")

# The script the tests drive. It does what the matrix does: it starts a child,
# it waits for it, and a signal makes it restore the controller and take every
# child with it.
#
# The child starts a child of its own, so the group has more than one member.
SCRIPT = '''#!/bin/sh
. "$1"
MARKER=$2
GRANDCHILD=$3
CHILD_FILE=$4

restore() {
	echo restored >>"$MARKER"
}

cleanup() {
	restore
	harness_kill_all
}

trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

harness_start "$MARKER.out" "$MARKER.err" \\
	sh -c 'sleep 300 & echo $! >"$1"; wait' sh "$GRANDCHILD"
echo "$HARNESS_PID" >"$CHILD_FILE"
harness_wait "$HARNESS_PID"
'''

# The same script with a child that refuses to be stopped by a signal: the
# harness has to end it anyway.
STUBBORN = '''#!/bin/sh
. "$1"
MARKER=$2
GRANDCHILD=$3
CHILD_FILE=$4

restore() {
	echo restored >>"$MARKER"
}

cleanup() {
	restore
	harness_kill_all
}

trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

harness_start "$MARKER.out" "$MARKER.err" \\
	sh -c 'trap "" TERM INT; sleep 300 & echo $! >"$1"; wait' sh "$GRANDCHILD"
echo "$HARNESS_PID" >"$CHILD_FILE"
harness_wait "$HARNESS_PID"
'''

# The same script with a leader that dies on the soft signal while the tool
# call it started ignores it. The leader is gone, so a mechanism that only
# watches the leader would call the group finished and leave the tool call
# behind: the group itself has to be ended.
LEADER_DIES = '''#!/bin/sh
. "$1"
MARKER=$2
GRANDCHILD=$3
CHILD_FILE=$4
STUBBORN_CHILD=$5

restore() {
	echo restored >>"$MARKER"
}

cleanup() {
	restore
	harness_kill_all
}

trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

harness_start "$MARKER.out" "$MARKER.err" \\
	sh -c 'sh "$1" & echo $! >"$2"; wait' sh "$STUBBORN_CHILD" "$GRANDCHILD"
echo "$HARNESS_PID" >"$CHILD_FILE"
harness_wait "$HARNESS_PID"
'''

# The child of the leader that ignores every signal: it is what a tool call
# that refuses to stop looks like.
STUBBORN_CHILD = """#!/bin/sh
trap '' TERM INT
sleep 300
"""

# The leader that ends by itself while the child it started keeps running. The
# leader's exit code is the answer of the wait, and the child that stayed
# behind has to be ended anyway: the group is what reaches it.
LEADER_EXITS = '''#!/bin/sh
. "$1"
WORK=$2
GRANDCHILD=$3
CHILD_FILE=$4

harness_start "$WORK/grandchild.out" "$WORK/grandchild.err" \\
	sh -c 'sleep 300 & echo $! >"$1"; exit 0' sh "$GRANDCHILD"
echo "$HARNESS_PID" >"$CHILD_FILE"
harness_wait "$HARNESS_PID"
echo "code=$?"
'''

# The script that drives the harness against a group that cannot be ended: the
# mechanism reports the group as alive, and the harness has to say so instead
# of calling it a success.
ALIVE_SCRIPT = '''#!/bin/sh
. "$1"
WORK=$2

# The group of the child survives every signal, so the mechanism reports it.
harness_group() {
	case "$1" in
	kill) echo alive ;;
	pgid) echo 4242 ;;
	*) echo gone ;;
	esac
}

harness_start "$WORK/one.out" "$WORK/one.err" sleep 300
first=$HARNESS_PID
harness_start "$WORK/two.out" "$WORK/two.err" sleep 300
second=$HARNESS_PID

harness_kill "$first"
echo "kill=$?"
echo "children=$HARNESS_CHILDREN"
echo "unstopped=$HARNESS_UNSTOPPED"

harness_kill_all
echo "all=$?"
echo "unstopped=$HARNESS_UNSTOPPED"

# The children are real processes: the stubbed mechanism never ends them.
kill -9 "$first" "$second" 2>/dev/null || true
'''

# The grace of the harness. A grace that cannot bound the wait is refused
# before the harness starts anything.
BAD_GRACES = ("0", "-1", "nan", "inf", "1e309", "soon", "60.5")
GOOD_GRACES = ("5", "0.5", "60")


def state_of(pid):
    """The state of a process, or None when the process is gone."""
    try:
        with open("/proc/%d/stat" % pid, encoding="utf-8") as handle:
            fields = handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return None
    return fields[0]


def group_of(pid):
    """The process group of a process, or None when the process is gone."""
    try:
        with open("/proc/%d/stat" % pid, encoding="utf-8") as handle:
            fields = handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return None
    return int(fields[2])


def running(pid):
    """Whether the process runs. A dead child is a zombie until it is reaped."""
    state = state_of(pid)
    return state is not None and state != "Z"


class HarnessChildTest(unittest.TestCase):
    """Every child of the harness leads a group of its own and dies with it."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.script = os.path.join(self.directory.name, "case.sh")
        with open(self.script, "w", encoding="utf-8") as handle:
            handle.write(SCRIPT)
        os.chmod(self.script, 0o755)
        self.marker = os.path.join(self.directory.name, "restored")
        self.grandchild_file = os.path.join(self.directory.name, "grandchild")
        self.child_file = os.path.join(self.directory.name, "child")
        # The child of the leader that ignores every signal. The name must not
        # be the one a test uses for a pid file: the script would overwrite it.
        self.stubborn_child = os.path.join(self.directory.name, "stubborn-child.sh")
        with open(self.stubborn_child, "w", encoding="utf-8") as handle:
            handle.write(STUBBORN_CHILD)
        os.chmod(self.stubborn_child, 0o755)

    def start(self):
        process = subprocess.Popen(
            [
                self.script,
                HARNESS,
                self.marker,
                self.grandchild_file,
                self.child_file,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(self.stop, process)
        return process

    def stop(self, process):
        """The run ends, and nothing of it stays behind.

        The soft signal comes first: the script handles it and ends the
        children it owns, so the group of every child is ended the way the
        harness ends it. The kill that cannot be refused is the last resort,
        and the groups the children lead are ended with it - a child leads a
        group of its own, so a kill of the script alone leaves it running.

        The group of this test is never signalled: a group that holds the
        test would take the test with it.
        """
        groups = self.groups_below(process.pid)
        if process.poll() is None:
            try:
                process.terminate()
                process.wait(timeout=30)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=30)
        for group in groups:
            self.end_the_group(group)
        for stream in (process.stdout, process.stderr):
            if stream is not None:
                stream.close()

    def descendants_of(self, pid):
        """The processes that descend from the pid.

        The parent of every process of the machine is read from /proc, so
        the tree of the run is known and not guessed.
        """
        parents = {}
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % entry, encoding="utf-8") as handle:
                    fields = handle.read().rsplit(") ", 1)[-1].split()
            except OSError:
                continue
            if not fields or fields[0] == "Z":
                continue
            parents[int(entry)] = int(fields[1])
        descendants = []
        frontier = [pid]
        while frontier:
            current = frontier.pop()
            for child, parent in parents.items():
                if parent == current and child not in descendants:
                    descendants.append(child)
                    frontier.append(child)
        return descendants

    def groups_below(self, pid):
        """The groups the processes below the pid lead.

        The group of this test is not one of them: the test is not a child
        of the run and its group is not the run's to end.
        """
        ours = os.getpgrp()
        groups = set()
        for child in self.descendants_of(pid):
            try:
                group = os.getpgid(child)
            except OSError:
                continue
            if group <= 1 or group == ours:
                continue
            groups.add(group)
        return groups

    def members_of(self, group):
        """The processes of the group that still run."""
        members = []
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % entry, encoding="utf-8") as handle:
                    fields = handle.read().rsplit(") ", 1)[-1].split()
            except OSError:
                continue
            if not fields or fields[0] == "Z":
                continue
            if int(fields[2]) == group:
                members.append(int(entry))
        return members

    def end_the_group(self, group):
        """The group is ended: the soft signal first, the kill that cannot
        be refused after it."""
        try:
            os.killpg(group, signal.SIGTERM)
        except OSError:
            return
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline and self.members_of(group):
            time.sleep(0.05)
        if self.members_of(group):
            try:
                os.killpg(group, signal.SIGKILL)
            except OSError:
                pass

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

    def wait_for_own_group(self, pid, seconds=15):
        """The group of a child, once it leads one of its own.

        The child sets the group when it starts, so a child that is still on
        its way is still on the group of the harness.
        """
        deadline = time.monotonic() + seconds
        while True:
            group = group_of(pid)
            if group == pid or time.monotonic() >= deadline:
                return group
            time.sleep(0.05)

    def test_the_child_leads_a_process_group_of_its_own(self):
        # The group of a child that shares the group of the harness would take
        # the harness with it when it is killed.
        process = self.start()
        child = self.wait_for(self.child_file)
        self.assertIsNotNone(child, "the script never named its child")
        pid = int(child)
        # The child sets its own group when it starts, so a child that is
        # still on its way is on the group of the harness. The test waits for
        # the group instead of reading it in that race.
        group = self.wait_for_own_group(pid)
        self.assertEqual(group, pid, "the child does not lead a group of its own")
        self.assertNotEqual(group, group_of(process.pid))

    def test_the_cleanup_leaves_no_process_behind(self):
        # The child of the harness leads a group of its own, and the tool
        # call it started is in that group: a cleanup that ends the script
        # alone leaves both of them running, and the next run of the suite
        # meets them.
        process = self.start()
        child = self.wait_for(self.child_file)
        self.assertIsNotNone(child, "the script never named its child")
        grandchild = self.wait_for(self.grandchild_file)
        self.assertIsNotNone(grandchild, "the child never named its own child")
        self.stop(process)
        deadline = time.monotonic() + 10
        while running(int(grandchild)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(running(int(child)), "the child outlived the cleanup")
        self.assertFalse(
            running(int(grandchild)), "the child's child outlived the cleanup"
        )

    def test_an_interrupt_reaches_the_child(self):
        # A background command ignores SIGINT while job control is off, so the
        # child takes the default signal: an interrupt has to stop it.
        process = self.start()
        child = self.wait_for(self.child_file)
        self.assertIsNotNone(child, "the script never named its child")
        # The interrupt is sent to a child that runs. A child of a background
        # job ignores the interrupt until it has taken the default signal
        # itself, and the child takes it when it starts - so an interrupt
        # that arrives before that is discarded and the test would measure
        # the race instead of the child.
        grandchild = self.wait_for(self.grandchild_file)
        self.assertIsNotNone(grandchild, "the child never named its own child")
        os.kill(int(child), signal.SIGINT)
        try:
            process.wait(timeout=30)
        except subprocess.TimeoutExpired:
            self.fail("the interrupt did not end the run")
        self.assertNotEqual(process.returncode, 0)
        self.assertFalse(running(int(child)), "the child outlived the interrupt")

    def test_a_signal_ends_the_children_and_restores_the_controller(self):
        # The scenario the reviewer named: the signal arrives while a request
        # runs, the controller is stopped, and the controller has to come back
        # while MCode and its children end.
        process = self.start()
        child = self.wait_for(self.child_file)
        self.assertIsNotNone(child, "the script never named its child")
        grandchild = self.wait_for(self.grandchild_file)
        self.assertIsNotNone(grandchild, "the child never named its own child")
        os.kill(process.pid, signal.SIGINT)
        try:
            process.wait(timeout=30)
        except subprocess.TimeoutExpired:
            self.fail("the signal did not end the run")
        self.assertEqual(process.returncode, 130)
        # The controller is restored by the trap, before the script ends.
        self.assertTrue(os.path.exists(self.marker), "the controller was not restored")
        deadline = time.monotonic() + 10
        while running(int(child)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(running(int(child)), "the child outlived the signal")
        deadline = time.monotonic() + 10
        while running(int(grandchild)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(running(int(grandchild)), "the child's child outlived the signal")

    def test_a_child_that_ignores_the_signal_is_killed(self):
        # A child that ignores SIGTERM must not outlive the harness: the kill
        # that cannot be refused ends it.
        stubborn = os.path.join(self.directory.name, "case.sh")
        with open(stubborn, "w", encoding="utf-8") as handle:
            handle.write(STUBBORN)
        os.chmod(stubborn, 0o755)
        child_file = os.path.join(self.directory.name, "stubborn-child")
        process = subprocess.Popen(
            [
                stubborn,
                HARNESS,
                self.marker,
                self.grandchild_file,
                child_file,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(self.stop, process)
        child = self.wait_for(child_file)
        self.assertIsNotNone(child, "the script never named its child")
        os.kill(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=30)
        except subprocess.TimeoutExpired:
            self.fail("the signal did not end the run")
        self.assertEqual(process.returncode, 143)
        deadline = time.monotonic() + 10
        while running(int(child)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(running(int(child)), "the child outlived the signal")

    def test_a_leader_that_dies_leaves_no_child_behind(self):
        # The leader ends on the soft signal, but the tool call it started
        # ignores it. A mechanism that only watches the leader would call the
        # group finished and leave the tool call behind: the group itself has
        # to be ended, and the harness has to end within a bounded time.
        dying = os.path.join(self.directory.name, "dying.sh")
        with open(dying, "w", encoding="utf-8") as handle:
            handle.write(LEADER_DIES)
        os.chmod(dying, 0o755)
        child_file = os.path.join(self.directory.name, "dying-child")
        process = subprocess.Popen(
            [
                dying,
                HARNESS,
                self.marker,
                self.grandchild_file,
                child_file,
                self.stubborn_child,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(self.stop, process)
        child = self.wait_for(child_file)
        self.assertIsNotNone(child, "the script never named its child")
        grandchild = self.wait_for(self.grandchild_file)
        self.assertIsNotNone(grandchild, "the child never named its own child")
        started = time.monotonic()
        os.kill(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=60)
        except subprocess.TimeoutExpired:
            self.fail("the signal did not end the run")
        elapsed = time.monotonic() - started
        self.assertEqual(process.returncode, 143)
        self.assertLess(elapsed, 45, "the harness took too long to end")
        deadline = time.monotonic() + 10
        while running(int(grandchild)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(
            running(int(grandchild)), "the child of the dead leader outlived the harness"
        )

    def test_a_leader_that_exits_leaves_no_child_behind(self):
        # The leader ends by itself with a code of 0, while the child it
        # started keeps running. The code is the answer of the wait, and the
        # child that stayed behind has to be ended anyway: the group is what
        # reaches it.
        script = os.path.join(self.directory.name, "exits.sh")
        with open(script, "w", encoding="utf-8") as handle:
            handle.write(LEADER_EXITS)
        os.chmod(script, 0o755)
        child_file = os.path.join(self.directory.name, "exits-child")
        output_file = os.path.join(self.directory.name, "exits.out")
        # The child that stays behind holds the output of the script, so the
        # output goes into a file: a pipe would stay open until the child ends.
        with open(output_file, "w", encoding="utf-8") as output:
            process = subprocess.Popen(
                [
                    script,
                    HARNESS,
                    self.directory.name,
                    self.grandchild_file,
                    child_file,
                ],
                stdout=output,
                stderr=subprocess.STDOUT,
            )
            self.addCleanup(self.stop, process)
            try:
                process.wait(timeout=60)
            except subprocess.TimeoutExpired:
                self.fail("the wait did not end")
        with open(output_file, encoding="utf-8") as handle:
            output = handle.read()
        self.assertEqual(process.returncode, 0, output)
        self.assertIn("code=0", output)
        grandchild = self.wait_for(self.grandchild_file)
        self.assertIsNotNone(grandchild, "the leader never named its own child")
        deadline = time.monotonic() + 10
        while running(int(grandchild)) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(
            running(int(grandchild)), "the child of the leader outlived the wait"
        )


class UnstoppedGroupTest(unittest.TestCase):
    """A group that cannot be ended is named, and the harness says so."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.script = os.path.join(self.directory.name, "alive.sh")
        with open(self.script, "w", encoding="utf-8") as handle:
            handle.write(ALIVE_SCRIPT)
        os.chmod(self.script, 0o755)

    def run_script(self):
        process = subprocess.run(
            [self.script, HARNESS, self.directory.name],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=120,
        )
        return process

    def lines(self, process):
        return [line.strip() for line in process.stdout.splitlines() if line.strip()]

    def test_a_group_that_survives_is_not_a_success(self):
        process = self.run_script()
        lines = self.lines(process)
        self.assertIn("kill=1", lines, "the kill of a live group reported success: %s" % lines)
        self.assertIn("all=1", lines, "the cleanup of a live group reported success: %s" % lines)

    def test_the_children_that_survive_stay_owned_by_the_harness(self):
        process = self.run_script()
        lines = self.lines(process)
        children = [line for line in lines if line.startswith("children=")]
        self.assertTrue(children, "the harness forgot the children it owns: %s" % lines)
        self.assertEqual(len(children[0].split()), 3, "a child was forgotten: %s" % children)

    def test_the_groups_that_survive_are_named(self):
        # The pid of the child and the group it leads: a cleanup that cannot
        # say which groups survived cannot be trusted.
        process = self.run_script()
        lines = self.lines(process)
        unstopped = [line for line in lines if line.startswith("unstopped=")]
        self.assertTrue(unstopped, "the groups that survived are not named: %s" % lines)
        self.assertIn("/4242", unstopped[0], "the group of the child is not named: %s" % lines)
        self.assertIn("/4242", unstopped[-1], "the groups of the cleanup are not named: %s" % lines)


class HarnessGraceTest(unittest.TestCase):
    """The grace of the harness bounds the wait."""

    def load(self, value):
        return subprocess.run(
            ["sh", "-c", '. "$1"', "sh", HARNESS],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=60,
            env=dict(os.environ, HARNESS_GRACE=value),
        )

    def test_a_grace_that_cannot_bound_the_wait_is_refused(self):
        # An endless grace would wait for a child that ignores the soft signal
        # forever, and the controller would stay stopped while it waits.
        for value in BAD_GRACES:
            with self.subTest(grace=value):
                run = self.load(value)
                self.assertNotEqual(
                    run.returncode, 0, "the harness started with the grace %s" % value
                )
                self.assertIn("HARNESS_GRACE", run.stderr, "the reason was not said")

    def test_an_ordinary_grace_is_accepted(self):
        for value in GOOD_GRACES:
            with self.subTest(grace=value):
                run = self.load(value)
                self.assertEqual(run.returncode, 0, run.stderr)


if __name__ == "__main__":
    unittest.main()
