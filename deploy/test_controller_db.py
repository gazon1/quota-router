"""The controller's database, as the acceptance matrix reads it.

The matrix has to wait for the usage row of a request it made: the proxy
posts the report in the background, so the row of a request can arrive after
the request itself is over. A reader that looks once calls that a failure.

The docker of these tests is a stub: it serves one SQLite file as if it were
the controller's database, and it can be told to write the row only on its
third snapshot - the delayed write the wait has to survive.
"""
import json
import os
import subprocess
import sqlite3
import tempfile
import threading
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "controller-db.py")

# The container is named by id: a name is not an identity, and the reader
# checks the compose labels of that very id before it copies anything.
CONTAINER = "c" * 64

# The docker of the test: it serves one database file as if it were the
# controller's, and it counts its own snapshots.
STUB = '''#!/usr/bin/env python3
import json
import os
import shutil
import sqlite3
import sys
import time

STATE = os.environ["STUB_STATE"]
DB = os.path.join(STATE, "db.sqlite")
LOG = os.environ.get("STUB_LOG")

arguments = sys.argv[1:]
if LOG:
    with open(LOG, "a", encoding="utf-8") as handle:
        handle.write(" ".join(arguments) + "\\n")


def count(name="calls"):
    path = os.path.join(STATE, name)
    if not os.path.exists(path):
        return 0
    with open(path, encoding="utf-8") as handle:
        return int(handle.read().strip() or "0")


def bump(name="calls"):
    # The value is read before the file is opened for writing: opening it
    # truncates it, and a count read afterwards would always be zero.
    value = count(name) + 1
    with open(os.path.join(STATE, name), "w", encoding="utf-8") as handle:
        handle.write(str(value))


if arguments[0] == "inspect":
    # The ownership check reads the compose labels of the container id itself.
    container = arguments[-1]
    bump("inspects")
    delay = os.environ.get("STUB_INSPECT_DELAY")
    # The delay can start at a given inspection: a wait whose last
    # inspection is cut short by its deadline needs a fast inspection first
    # and a slow one after it, and the speed of the machine must not decide
    # whether the test is about the deadline.
    from_inspection = int(os.environ.get("STUB_INSPECT_DELAY_FROM", "0") or "0")
    if delay and count("inspects") >= from_inspection:
        time.sleep(float(delay))
    print(json.dumps([{
        "Id": os.environ.get("STUB_INSPECT_ID", container),
        "Config": {"Labels": {
            "com.docker.compose.project": os.environ.get(
                "STUB_PROJECT", "quota-router-acceptance"),
            "com.docker.compose.service": os.environ.get(
                "STUB_SERVICE", "quota-controller"),
        }},
        "State": {"Running": True},
    }]))
    sys.exit(0)
if arguments[0] == "exec":
    container = arguments[1]
    if "backup" in arguments:
        if os.environ.get("STUB_HANG"):
            # A docker that accepts the command and never answers it.
            time.sleep(300)
        bump()
        delay = os.environ.get("STUB_BACKUP_DELAY")
        # The delay can start at a given backup: a wait whose last snapshot
        # is cut short by its deadline needs a fast snapshot first and a
        # slow one after it, and the speed of the machine must not decide
        # whether the test is about the deadline.
        from_snapshot = int(os.environ.get("STUB_BACKUP_DELAY_FROM", "0") or "0")
        if delay and count() >= from_snapshot:
            # A snapshot that takes most of the time the wait has.
            time.sleep(float(delay))
        after = os.environ.get("STUB_INSERT_AFTER")
        if after and count() >= int(after):
            row = json.loads(os.environ["STUB_ROW"])
            connection = sqlite3.connect(DB)
            connection.execute(
                "insert into usage_records (request_id, attempt, provider, model, "
                "source, outcome, decision_id, received_at) values (?, 1, ?, ?, ?, ?, ?, ?)",
                (
                    row["request_id"], row["provider"], row["model"], row["source"],
                    row["outcome"], row.get("decision_id"), row["received_at"],
                ),
            )
            connection.commit()
            connection.close()
        target = arguments[-1]
        path = os.path.join(STATE, "container", target.lstrip("/"))
        os.makedirs(os.path.dirname(path), exist_ok=True)
        if os.environ.get("STUB_CORRUPT"):
            with open(path, "wb") as handle:
                handle.write(b"this is not a database")
        else:
            shutil.copyfile(DB, path)
        sys.exit(0)
    if "rm" in arguments:
        target = arguments[-1]
        path = os.path.join(STATE, "container", target.lstrip("/"))
        if os.path.exists(path):
            os.remove(path)
        sys.exit(0)
    sys.exit(1)
if arguments[0] == "cp":
    container, _, inner = arguments[1].partition(":")
    if os.environ.get("STUB_CP_FAIL"):
        sys.stderr.write("the copy failed\\n")
        sys.exit(1)
    path = os.path.join(STATE, "container", inner.lstrip("/"))
    shutil.copyfile(path, arguments[2])
    sys.exit(0)
sys.exit(1)
'''

SCHEMA = """
CREATE TABLE usage_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT,
    attempt INTEGER NOT NULL,
    provider TEXT NOT NULL,
    model TEXT,
    source TEXT NOT NULL,
    outcome TEXT NOT NULL,
    decision_id TEXT,
    received_at TEXT NOT NULL
)
"""


class ControllerDbTest(unittest.TestCase):
    """The snapshot, the reads and the wait."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = os.path.join(self.directory.name, "state")
        os.makedirs(self.state)
        # The stub docker.
        self.stub = os.path.join(self.directory.name, "docker")
        with open(self.stub, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(self.stub, 0o755)
        # The controller's database, empty for now.
        self.database = os.path.join(self.state, "db.sqlite")
        connection = sqlite3.connect(self.database)
        connection.executescript(SCHEMA)
        connection.commit()
        connection.close()
        self.snapshot = os.path.join(self.directory.name, "snapshot.db")
        self.log = os.path.join(self.state, "docker.log")
        self.row = {
            "request_id": "proxy-call-1",
            "provider": "minimax",
            "model": "fast",
            "source": "litellm.proxy",
            "outcome": "SUCCESS",
            "decision_id": "5e0224dc5a8fa62cb6e82aaf",
            "received_at": "2026-12-01T19:05:54Z",
        }

    def run_helper(self, *arguments, insert_after=None, row=None, corrupt=False, cp_fail=False,
                   extra=None):
        environment = dict(os.environ)
        environment["PATH"] = self.directory.name + os.pathsep + environment["PATH"]
        environment["STUB_STATE"] = self.state
        environment["STUB_LOG"] = self.log
        if insert_after is not None:
            environment["STUB_INSERT_AFTER"] = str(insert_after)
        if row is not None:
            environment["STUB_ROW"] = json.dumps(row)
        if corrupt:
            environment["STUB_CORRUPT"] = "1"
        if cp_fail:
            environment["STUB_CP_FAIL"] = "1"
        environment.update(extra or {})
        return subprocess.run(
            [HELPER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=120,
        )

    def snapshot_arguments(self, out=None):
        return (
            "snapshot", "--container", CONTAINER, "--db", "/var/lib/db.sqlite",
            "--out", out or self.snapshot,
        )

    def container_files(self):
        """The files that are left in the container."""
        found = []
        for root, _, names in os.walk(os.path.join(self.state, "container")):
            for name in names:
                found.append(os.path.join(root, name))
        return found

    def backup_targets(self):
        """The path every snapshot was written to inside the container."""
        targets = []
        if not os.path.exists(self.log):
            return targets
        with open(self.log, encoding="utf-8") as handle:
            for line in handle:
                parts = line.split()
                if "backup" in parts:
                    targets.append(parts[-1])
        return targets

    def await_arguments(self, *extra, timeout=6):
        return (
            "await", "--container", CONTAINER, "--db", "/var/lib/db.sqlite",
            "--out", self.snapshot, "--timeout", str(timeout), "--interval", "1",
        ) + extra

    def stub_calls(self):
        with open(os.path.join(self.state, "calls"), encoding="utf-8") as handle:
            return int(handle.read().strip() or "0")

    def test_a_snapshot_is_a_copy_of_the_database(self):
        run = self.run_helper(*self.snapshot_arguments())
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertTrue(os.path.exists(self.snapshot))
        connection = sqlite3.connect(self.snapshot)
        count = connection.execute("select count(*) from usage_records").fetchone()[0]
        connection.close()
        self.assertEqual(count, 0)

    def test_a_snapshot_that_does_not_survive_the_copy_is_a_failed_read(self):
        # A copy that is not a database is not a snapshot: the read fails
        # instead of reading as a database that lost its rows.
        run = self.run_helper(*self.snapshot_arguments(), corrupt=True)
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stderr)
        self.assertFalse(os.path.exists(self.snapshot))

    def test_the_count_holds_the_filters(self):
        self.run_helper(*self.snapshot_arguments(), insert_after=1, row=self.row)
        run = self.run_helper("count", "--file", self.snapshot, "--decision", self.row["decision_id"])
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(run.stdout.strip(), "1")
        run = self.run_helper("count", "--file", self.snapshot, "--decision", "no-such-decision")
        self.assertEqual(run.stdout.strip(), "0")
        run = self.run_helper("count", "--file", self.snapshot, "--model", "fast")
        self.assertEqual(run.stdout.strip(), "1")
        run = self.run_helper("count", "--file", self.snapshot, "--model", "slow")
        self.assertEqual(run.stdout.strip(), "0")
        run = self.run_helper("count", "--file", self.snapshot, "--outcome", "CANCELLED")
        self.assertEqual(run.stdout.strip(), "0")

    def test_the_max_id_names_the_rows_that_came_after_it(self):
        self.run_helper(*self.snapshot_arguments(), insert_after=1, row=self.row)
        run = self.run_helper("max-id", "--file", self.snapshot)
        self.assertEqual(run.stdout.strip(), "1")
        run = self.run_helper("count", "--file", self.snapshot, "--after-id", "1")
        self.assertEqual(run.stdout.strip(), "0")

    def test_the_wait_survives_a_row_that_arrives_late(self):
        # The row is written only on the third snapshot: the wait has to look
        # again, and it has to find the row it was waiting for.
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"]),
            insert_after=3, row=self.row,
        )
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(run.stdout.strip(), "1")
        self.assertGreaterEqual(self.stub_calls(), 3)

    def test_the_wait_gives_up_and_says_what_it_saw(self):
        # No row ever arrives: the wait is bounded, and it says so.
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"]),
            insert_after=1000, row=self.row,
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("no matching row", run.stderr)
        self.assertIn("snapshot", run.stderr)
        self.assertEqual(run.stdout.strip(), "")

    def test_the_wait_reports_a_snapshot_that_failed(self):
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"]), corrupt=True
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stderr)

    def test_the_wait_reports_the_reason_of_a_snapshot_that_the_deadline_cut_short(self):
        # Every command of a snapshot gets the time that is left until the
        # deadline, so the last snapshot of a wait is cut short when the
        # machine is slow. The cut says that the wait ran out of time and
        # not why the row was not there, so it must not replace the reason
        # of a snapshot that failed on its own.
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"], timeout=6),
            corrupt=True,
            # The first snapshot is fast and fails on its own, the second
            # one hangs and is cut short by the deadline: the wait has to
            # say both, and the reason of the first one must not be lost.
            extra={"STUB_BACKUP_DELAY": "10", "STUB_BACKUP_DELAY_FROM": "2"},
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stderr)

    def test_the_wait_reports_the_reason_of_a_snapshot_whose_inspection_was_cut_short(self):
        # The inspection of the container is the first call of a snapshot,
        # and it gets the time that is left as well: an inspection that the
        # deadline cut short says nothing about the database and must not
        # replace the reason of a snapshot that failed on its own.
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"], timeout=6),
            corrupt=True,
            # The first inspection is fast and the copy that follows it is
            # not readable, the second inspection hangs and is cut short.
            extra={"STUB_INSPECT_DELAY": "10", "STUB_INSPECT_DELAY_FROM": "2"},
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stderr)

    def test_a_hanging_docker_call_does_not_outlast_the_deadline(self):
        # A docker that accepts the command and never answers it must not
        # hold the wait past the time it was given: the call inside the wait
        # gets the time that is left, and the wait stops when the deadline is
        # reached.
        started = time.monotonic()
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"], timeout=5),
            extra={"STUB_HANG": "1"},
        )
        elapsed = time.monotonic() - started
        self.assertEqual(run.returncode, 1)
        self.assertLess(elapsed, 20, "the wait took %.1fs for a timeout of 5s" % elapsed)
        self.assertIn("did not answer within", run.stderr)

    def test_a_snapshot_that_nearly_exhausted_the_deadline_stops_the_wait(self):
        # The first snapshot takes almost the whole time the wait has. The
        # deadline is then reached, and the wait stops: it does not start
        # another snapshot that has no time left to run in.
        started = time.monotonic()
        run = self.run_helper(
            *self.await_arguments("--decision", self.row["decision_id"], timeout=5),
            insert_after=2, row=self.row,
            extra={"STUB_BACKUP_DELAY": "4.5"},
        )
        elapsed = time.monotonic() - started
        self.assertEqual(run.returncode, 1, run.stderr)
        self.assertLess(elapsed, 8, "the wait took %.1fs for a timeout of 5s" % elapsed)
        self.assertEqual(self.stub_calls(), 1)
        self.assertIn("no matching row", run.stderr)


class SnapshotPathTest(unittest.TestCase):
    """Every snapshot has a path of its own inside the container."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = os.path.join(self.directory.name, "state")
        os.makedirs(self.state)
        self.stub = os.path.join(self.directory.name, "docker")
        with open(self.stub, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(self.stub, 0o755)
        self.database = os.path.join(self.state, "db.sqlite")
        connection = sqlite3.connect(self.database)
        connection.executescript(SCHEMA)
        connection.commit()
        connection.close()
        self.log = os.path.join(self.state, "docker.log")

    def run_helper(self, *arguments, cp_fail=False):
        environment = dict(os.environ)
        environment["PATH"] = self.directory.name + os.pathsep + environment["PATH"]
        environment["STUB_STATE"] = self.state
        environment["STUB_LOG"] = self.log
        if cp_fail:
            environment["STUB_CP_FAIL"] = "1"
        return subprocess.run(
            [HELPER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=120,
        )

    def snapshot_arguments(self, out):
        return (
            "snapshot", "--container", CONTAINER, "--db", "/var/lib/db.sqlite",
            "--out", out,
        )

    def container_files(self):
        found = []
        for root, _, names in os.walk(os.path.join(self.state, "container")):
            for name in names:
                found.append(os.path.join(root, name))
        return found

    def backup_targets(self):
        targets = []
        if not os.path.exists(self.log):
            return targets
        with open(self.log, encoding="utf-8") as handle:
            for line in handle:
                parts = line.split()
                if "backup" in parts:
                    targets.append(parts[-1])
        return targets

    def test_a_snapshot_is_written_to_a_path_of_its_own(self):
        out = os.path.join(self.directory.name, "snapshot.db")
        run = self.run_helper(*self.snapshot_arguments(out))
        self.assertEqual(run.returncode, 0, run.stderr)
        targets = self.backup_targets()
        self.assertEqual(len(targets), 1)
        self.assertTrue(targets[0].startswith("/var/lib/quota-router/"), targets[0])
        self.assertNotEqual(targets[0], "/var/lib/quota-router/acceptance-snapshot.db")

    def test_the_copy_in_the_container_is_removed_again(self):
        out = os.path.join(self.directory.name, "snapshot.db")
        run = self.run_helper(*self.snapshot_arguments(out))
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(self.container_files(), [])

    def test_two_parallel_snapshots_do_not_share_their_path(self):
        # Two acceptance runs that share the container must not overwrite or
        # delete each other's copy.
        first = os.path.join(self.directory.name, "first.db")
        second = os.path.join(self.directory.name, "second.db")
        runs = {}

        def take(name, out):
            runs[name] = self.run_helper(*self.snapshot_arguments(out))

        threads = [
            threading.Thread(target=take, args=("first", first)),
            threading.Thread(target=take, args=("second", second)),
        ]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        self.assertEqual(runs["first"].returncode, 0, runs["first"].stderr)
        self.assertEqual(runs["second"].returncode, 0, runs["second"].stderr)
        self.assertTrue(os.path.exists(first))
        self.assertTrue(os.path.exists(second))
        targets = self.backup_targets()
        self.assertEqual(len(targets), 2)
        self.assertNotEqual(targets[0], targets[1])
        self.assertEqual(self.container_files(), [])

    def test_a_copy_that_failed_leaves_nothing_behind_in_the_container(self):
        out = os.path.join(self.directory.name, "snapshot.db")
        run = self.run_helper(*self.snapshot_arguments(out), cp_fail=True)
        self.assertEqual(run.returncode, 1)
        self.assertFalse(os.path.exists(out))
        self.assertEqual(self.container_files(), [])

    def test_a_copy_that_is_not_readable_leaves_nothing_behind(self):
        out = os.path.join(self.directory.name, "snapshot.db")
        environment = dict(os.environ)
        environment["PATH"] = self.directory.name + os.pathsep + environment["PATH"]
        environment["STUB_STATE"] = self.state
        environment["STUB_LOG"] = self.log
        environment["STUB_CORRUPT"] = "1"
        run = subprocess.run(
            [HELPER] + list(self.snapshot_arguments(out)),
            env=environment,
            capture_output=True,
            text=True,
            timeout=120,
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stderr)
        self.assertFalse(os.path.exists(out))
        self.assertEqual(self.container_files(), [])

    def test_a_read_error_is_not_an_empty_database(self):
        missing = os.path.join(self.directory.name, "missing.db")
        run = self.run_helper("count", "--file", missing)
        self.assertEqual(run.returncode, 1)
        self.assertIn("could not be read", run.stderr)
        self.assertEqual(run.stdout.strip(), "")


class ContainerOwnershipTest(unittest.TestCase):
    """The database is read from the acceptance controller and from no one else.

    The reader checks the compose labels of the very id it is given before it
    copies anything, so a container of another project - the operator's own
    deployment - is never read. A docker call that never answers is a failed
    read, never an empty database.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = os.path.join(self.directory.name, "state")
        os.makedirs(self.state)
        self.stub = os.path.join(self.directory.name, "docker")
        with open(self.stub, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(self.stub, 0o755)
        self.snapshot = os.path.join(self.directory.name, "snapshot.db")
        self.log = os.path.join(self.state, "docker.log")
        # The controller's database the stub serves.
        database = os.path.join(self.state, "db.sqlite")
        connection = sqlite3.connect(database)
        connection.executescript(SCHEMA)
        connection.commit()
        connection.close()

    def run_helper(self, *arguments, extra=None):
        environment = dict(os.environ)
        environment["PATH"] = self.directory.name + os.pathsep + environment["PATH"]
        environment["STUB_STATE"] = self.state
        environment["STUB_LOG"] = self.log
        environment.update(extra or {})
        return subprocess.run(
            [HELPER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=120,
        )

    def snapshot_arguments(self, container=CONTAINER):
        return (
            "snapshot", "--container", container, "--db", "/var/lib/db.sqlite",
            "--out", self.snapshot,
        )

    def backups(self):
        """The snapshots that were taken inside the container."""
        if not os.path.exists(self.log):
            return []
        with open(self.log, encoding="utf-8") as handle:
            return [line for line in handle.read().splitlines() if "backup" in line]

    def test_the_database_of_the_acceptance_controller_is_read(self):
        run = self.run_helper(*self.snapshot_arguments())
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(len(self.backups()), 1)

    def test_the_database_of_another_project_is_never_read(self):
        # The operator's own deployment: same service name, other project.
        run = self.run_helper(*self.snapshot_arguments(), extra={"STUB_PROJECT": "quota-router"})
        self.assertEqual(run.returncode, 1)
        self.assertIn("quota-router", run.stderr)
        self.assertEqual(self.backups(), [])

    def test_a_name_is_not_an_id(self):
        run = self.run_helper(*self.snapshot_arguments(container="controller"))
        self.assertEqual(run.returncode, 1)
        self.assertIn("not a container id", run.stderr)
        self.assertEqual(self.backups(), [])

    def test_a_docker_call_that_never_answers_is_a_failed_read(self):
        # A timeout is an error, not an empty database: an empty database would
        # read as a controller that lost its rows.
        run = self.run_helper(
            *self.snapshot_arguments(),
            extra={"STUB_HANG": "1", "QUOTA_ROUTER_DOCKER_TIMEOUT": "1"},
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("did not answer within 1s", run.stderr)
        self.assertFalse(os.path.exists(self.snapshot))


if __name__ == "__main__":
    unittest.main()
