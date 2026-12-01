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
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "controller-db.py")

# The docker of the test: it serves one database file as if it were the
# controller's, and it counts its own snapshots.
STUB = '''#!/usr/bin/env python3
import json
import os
import shutil
import sqlite3
import sys

STATE = os.environ["STUB_STATE"]
DB = os.path.join(STATE, "db.sqlite")
COUNTER = os.path.join(STATE, "calls")


def count():
    if not os.path.exists(COUNTER):
        return 0
    with open(COUNTER, encoding="utf-8") as handle:
        return int(handle.read().strip() or "0")


def bump():
    # The value is read before the file is opened for writing: opening it
    # truncates it, and a count read afterwards would always be zero.
    value = count() + 1
    with open(COUNTER, "w", encoding="utf-8") as handle:
        handle.write(str(value))


arguments = sys.argv[1:]
if arguments[0] == "exec":
    container = arguments[1]
    if "backup" in arguments:
        bump()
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
        self.row = {
            "request_id": "proxy-call-1",
            "provider": "minimax",
            "model": "fast",
            "source": "litellm.proxy",
            "outcome": "SUCCESS",
            "decision_id": "5e0224dc5a8fa62cb6e82aaf",
            "received_at": "2026-12-01T19:05:54Z",
        }

    def run_helper(self, *arguments, insert_after=None, row=None, corrupt=False):
        environment = dict(os.environ)
        environment["PATH"] = self.directory.name + os.pathsep + environment["PATH"]
        environment["STUB_STATE"] = self.state
        if insert_after is not None:
            environment["STUB_INSERT_AFTER"] = str(insert_after)
        if row is not None:
            environment["STUB_ROW"] = json.dumps(row)
        if corrupt:
            environment["STUB_CORRUPT"] = "1"
        return subprocess.run(
            [HELPER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=120,
        )

    def snapshot_arguments(self):
        return (
            "snapshot", "--container", "controller", "--db", "/var/lib/db.sqlite",
            "--out", self.snapshot,
        )

    def await_arguments(self, *extra):
        return (
            "await", "--container", "controller", "--db", "/var/lib/db.sqlite",
            "--out", self.snapshot, "--timeout", "6", "--interval", "1",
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


if __name__ == "__main__":
    unittest.main()
