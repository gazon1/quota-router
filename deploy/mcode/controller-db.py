#!/usr/bin/env python3
"""The controller's database, as the acceptance matrix reads it.

The database lives in the controller's volume, so a read takes a snapshot of it
first: the controller's own backup tool writes a consistent copy (VACUUM INTO)
inside the container, the copy is brought to the host, and the copy is checked
there. Every snapshot has a path of its own inside the container, so two
acceptance runs that share the container do not overwrite or delete each
other's copy. A snapshot that could not be taken is a failed read - never an
empty database, which would read as a controller that lost its rows.

The wait for a row is bounded by one deadline and says what it saw: every
docker call of the wait gets the time that is left, so the whole wait stays
inside the time the caller asked for. A usage report leaves the
request path - it is posted by a background task - so the row of a request can
arrive after the request itself is over. A reader that looks once would call
that a failure, so the reader waits, and when it gives up it says how many
snapshots it took, how many rows the last one held and whether the last
snapshot failed at all.

The container is named by id, never by name: a name is not an identity, and
between the check and the read the name can point at another container. Every
read checks the compose labels of that very id before it copies anything, so
the database of a container that is not the acceptance controller is never
read (issue #127).

Usage:
    controller-db.py snapshot --container <id> --db <path> --out <file>
    controller-db.py count --file <file> [--decision <id>] [--model <m>]
                             [--after-id <n>] [--outcome <o>] [--source <s>]
    controller-db.py max-id --file <file>
    controller-db.py tail --file <file> [--limit <n>]
    controller-db.py await --container <id> --db <path> --out <file>
                             [--decision <id>] [--model <m>] [--after-id <n>]
                             [--outcome <o>] [--source <s>]
                             --timeout <seconds> --interval <seconds>

Exit codes:
    0  the row is there (or the read succeeded)
    1  the row did not arrive within the timeout / the snapshot failed
    2  the helper was used wrongly
"""
import argparse
import contextlib
import importlib.util
import io
import os
import shutil
import sqlite3
import subprocess
import sys
import time
import uuid

# The controller binary inside the container. It takes the snapshot the read
# works on.
CONTROLLER_BIN = "/usr/local/bin/quota-controller"
# Where the snapshot is written inside the container. The container's own
# volume, not a path of the host.
TARGET_DIR = "/var/lib/quota-router"

# Every docker call is bounded. A daemon that accepts a command and never
# answers must not hold the acceptance run forever, and a call that timed out
# is a failed read - never an empty database.
DOCKER_TIMEOUT = int(os.environ.get("QUOTA_ROUTER_DOCKER_TIMEOUT", "60"))


def container_helper():
    """The sibling helper that knows what the acceptance controller is.

    The rules of the ownership check live in one place: the helper that stops
    the container checks the same labels, so a reader of the database cannot
    accept a container the stopper would refuse.
    """
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "acceptance-container.py")
    spec = importlib.util.spec_from_file_location("acceptance_container", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def verify_container(container, deadline=None):
    """Whether the container id names the acceptance controller.

    Returns (ok, reason). The labels are read from that very id, so a
    container of another project is refused - and so is a name, because a name
    is not an identity.

    The deadline is the wait the snapshot is part of: the inspection gets only
    the time that is left, so a daemon that never answers cannot outlast the
    wait that asked for the snapshot.
    """
    helper = container_helper()
    if not helper.ID_PATTERN.match(container):
        return False, (
            "the container %s is not a container id, so its database is not read" % container
        )
    left = remaining(deadline)
    entry = helper.inspect_container(container, timeout=left)
    if entry is None:
        if expired(deadline):
            # The inspection was given the time that was left and did not
            # answer in it: the deadline cut it short. The reason says so,
            # so that it is not read as a container that is not ours.
            return False, "the inspection command did not answer within %s" % (
                describe_timeout(left),
            )
        return False, (
            "the container %s could not be examined, so its database is not read" % container
        )
    if not helper.resolves_to_itself(entry, container):
        return False, (
            "the container %s does not resolve to itself, so its database is not read" % container
        )
    project = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_PROJECT", helper.DEFAULT_PROJECT)
    service = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_SERVICE", helper.DEFAULT_SERVICE)
    captured = io.StringIO()
    with contextlib.redirect_stderr(captured):
        code = helper.check_labels(entry, container, project, service)
    if code != 0:
        lines = [line.strip() for line in captured.getvalue().splitlines() if line.strip()]
        detail = lines[-1] if lines else "it is not the acceptance controller"
        return False, "the container %s is refused: %s" % (container, detail)
    return True, ""


def snapshot_target(out):
    """The path of one snapshot inside the container.

    Every snapshot gets its own path: two acceptance runs that share the
    container must not overwrite each other's copy, and must not delete it
    either. The name of the host file is part of it, so a snapshot that is
    looked at in the container is traceable to the file it came from.
    """
    name = os.path.basename(out) or "snapshot"
    name = "".join(
        character if character.isalnum() or character in "-_." else "-"
        for character in name
    )
    return "%s/acceptance-snapshot-%s-%s.db" % (TARGET_DIR, name, uuid.uuid4().hex)


def run(command, timeout=None):
    """One command, with its output captured, or None when it timed out."""
    try:
        return subprocess.run(
            command,
            capture_output=True,
            text=True,
            timeout=DOCKER_TIMEOUT if timeout is None else timeout,
        )
    except subprocess.TimeoutExpired:
        return None
    except OSError:
        return None


def remaining(deadline):
    """The seconds left until the deadline, or None when there is none.

    A deadline is one moment in time, not a budget per command: every command
    of a snapshot gets what is left of it, so the whole snapshot and the whole
    wait stay inside the time the caller asked for.
    """
    if deadline is None:
        return None
    left = deadline - time.monotonic()
    return left if left > 0 else 0.0


def expired(deadline):
    """Whether the deadline is behind us.

    A call that was given the time that was left and did not answer in it
    ends behind the deadline: that is what tells a call that ran out of
    time from a call that failed for another reason.
    """
    return deadline is not None and time.monotonic() >= deadline


def cut_short(reason):
    """Whether the deadline cut this snapshot short.

    Every command of a snapshot gets the time that is left until the
    deadline, and the last snapshot of a wait is therefore cut short when
    the machine is slow: the call of the daemon does not answer in the
    sliver of time that is left, and the snapshot says that the wait ran
    out of time. Such a snapshot says nothing about the database, so its
    reason is not the reason of the wait.
    """
    return "the deadline expired" in reason or "did not answer within" in reason


def describe_timeout(timeout):
    """The time a call was given, as it is written in a message."""
    if timeout is None:
        return "%ds" % DOCKER_TIMEOUT
    if float(timeout).is_integer():
        return "%ds" % int(timeout)
    return "%.1fs" % timeout


def first_line(text):
    for line in (text or "").splitlines():
        if line.strip():
            return line.strip()
    return ""


def check_snapshot(path):
    """Whether the copy on the host is a database that can be read."""
    try:
        connection = sqlite3.connect(path)
        if connection.execute("pragma integrity_check").fetchone()[0] != "ok":
            return False, "the copy on the host is not intact"
        connection.execute("select count(*) from usage_records").fetchone()
        connection.close()
    except Exception as exc:
        return False, "the copy on the host is not readable: %s" % (exc,)
    return True, ""


def take_snapshot(container, db, out, controller_bin=CONTROLLER_BIN, deadline=None):
    """A consistent copy of the controller's database on the host.

    Returns (ok, reason). A snapshot that could not be taken is a failed read,
    never an empty database.

    The copy inside the container has a path of its own, and it is removed
    again on every way out - a copy that failed to reach the host leaves
    nothing behind, and the removal never touches the copy of another run.

    The container is checked before anything is copied: only the acceptance
    controller's own database is read.

    Every docker call gets the time that is left until the deadline, so a
    snapshot that runs into the deadline does not push the wait that asked for
    it beyond it.
    """
    ok, reason = verify_container(container, deadline)
    if not ok:
        return False, reason
    if os.path.exists(out):
        os.remove(out)
    target = snapshot_target(out)
    try:
        left = remaining(deadline)
        if left is not None and left <= 0:
            return False, "the deadline expired before the snapshot was taken"
        result = run([
            "docker", "exec", container, controller_bin, "backup", "--path", db, target,
        ], timeout=left)
        if result is None:
            return False, "the backup command did not answer within %s" % describe_timeout(left)
        if result.returncode != 0:
            return False, "the controller's backup failed: %s" % (
                first_line(result.stderr) or "no reason given"
            )
        left = remaining(deadline)
        if left is not None and left <= 0:
            return False, "the deadline expired before the copy was made"
        result = run(["docker", "cp", "%s:%s" % (container, target), out], timeout=left)
        if result is None:
            # A copy that did not arrive is not a database: it must not be
            # left behind to be read as one.
            if os.path.exists(out):
                os.remove(out)
            return False, "the copy command did not answer within %s" % describe_timeout(left)
        if result.returncode != 0:
            # A copy that did not arrive is not a database: it must not be
            # left behind to be read as one.
            if os.path.exists(out):
                os.remove(out)
            return False, "the snapshot did not reach the host: %s" % (
                first_line(result.stderr) or "no reason given"
            )
        ok, reason = check_snapshot(out)
        if not ok and os.path.exists(out):
            os.remove(out)
        return ok, reason
    finally:
        # The copy in the container is of no use to anybody else, and it is
        # this run's own file. The removal gets the time that is left, and at
        # least a second: a copy that stays behind is garbage in the volume.
        left = remaining(deadline)
        run(
            ["docker", "exec", container, "rm", "-f", target],
            timeout=DOCKER_TIMEOUT if left is None else max(left, 1.0),
        )


def where(filters):
    """The SQL of the filters a read holds."""
    clauses = []
    values = []
    if filters.get("decision") is not None:
        clauses.append("decision_id = ?")
        values.append(filters["decision"])
    if filters.get("model") is not None:
        clauses.append("model = ?")
        values.append(filters["model"])
    if filters.get("after_id") is not None:
        clauses.append("id > ?")
        values.append(int(filters["after_id"]))
    if filters.get("outcome") is not None:
        clauses.append("outcome = ?")
        values.append(filters["outcome"])
    if filters.get("source") is not None:
        clauses.append("source = ?")
        values.append(filters["source"])
    if not clauses:
        return "", []
    return " where " + " and ".join(clauses), values


def count_rows(path, filters):
    """The number of rows that match the filters, or None when unreadable."""
    clause, values = where(filters)
    try:
        connection = sqlite3.connect(path)
        count = connection.execute(
            "select count(*) from usage_records" + clause, values
        ).fetchone()[0]
        connection.close()
    except Exception:
        return None
    return count


def max_id(path):
    """The highest row id, or -1 when the database holds no row."""
    try:
        connection = sqlite3.connect(path)
        row = connection.execute("select max(id) from usage_records").fetchone()[0]
        connection.close()
    except Exception:
        return -1
    return -1 if row is None else row


def tail(path, limit=5):
    """The last rows, redacted: no request id, no credential, no prompt."""
    try:
        connection = sqlite3.connect(path)
        rows = connection.execute(
            "select provider, model, source, outcome, stream_state, input_tokens, "
            "output_tokens from usage_records order by received_at desc limit ?",
            (limit,),
        ).fetchall()
        connection.close()
    except Exception:
        return []
    return rows


def await_row(container, db, out, filters, timeout, interval, controller_bin):
    """Wait for a row that matches the filters.

    Returns (count, diagnostics). The count is the number of rows the last
    snapshot held; the diagnostics say what the wait saw when it gave up.

    The timeout is one deadline for the whole wait: every snapshot gets the
    time that is left, and the wait stops when the deadline is reached instead
    of starting a snapshot that has no time to run in.

    The reason of the wait is the reason of a snapshot that failed on its
    own. The last snapshot of a wait is often cut short by the deadline, and
    its reason says that the wait ran out of time and not why the row was
    not there: the cut is reported beside the reason, and it never replaces
    it.
    """
    deadline = time.monotonic() + timeout
    snapshots = 0
    last_count = 0
    last_reason = ""
    cut_reason = ""
    while True:
        left = remaining(deadline)
        if left is not None and left <= 0:
            break
        snapshots += 1
        ok, reason = take_snapshot(container, db, out, controller_bin, deadline=deadline)
        if ok:
            count = count_rows(out, filters)
            if count is None:
                last_reason = "the snapshot could not be read"
                cut_reason = ""
            else:
                last_count = count
                if count > 0:
                    return count, ""
        else:
            if cut_short(reason):
                # The deadline cut this snapshot short. The reason of an
                # earlier snapshot is the reason of the wait, so it is kept.
                cut_reason = reason
            else:
                last_reason = reason
                cut_reason = ""
        left = remaining(deadline)
        if left is not None and left <= 0:
            break
        time.sleep(interval if left is None else min(interval, left))
    diagnostics = "no matching row after %d snapshot(s) in %.0fs" % (
        snapshots, timeout,
    )
    diagnostics += " (the last snapshot held %d row(s)" % (last_count,)
    if last_reason:
        diagnostics += "; a snapshot failed: %s" % (last_reason,)
    if cut_reason:
        diagnostics += "; the last snapshot was cut short by the deadline: %s" % (cut_reason,)
    diagnostics += ")"
    return 0, diagnostics


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    snapshot = commands.add_parser("snapshot", help="take a consistent copy of the database")
    snapshot.add_argument("--container", required=True)
    snapshot.add_argument("--db", required=True)
    snapshot.add_argument("--out", required=True)
    snapshot.add_argument("--controller-bin", default=CONTROLLER_BIN)

    def filters_of(command):
        command.add_argument("--decision")
        command.add_argument("--model")
        command.add_argument("--after-id", type=int)
        command.add_argument("--outcome")
        command.add_argument("--source")

    count = commands.add_parser("count", help="count the rows that match")
    count.add_argument("--file", required=True)
    filters_of(count)

    highest = commands.add_parser("max-id", help="the highest row id")
    highest.add_argument("--file", required=True)

    rows = commands.add_parser("tail", help="the last rows, redacted")
    rows.add_argument("--file", required=True)
    rows.add_argument("--limit", type=int, default=5)

    waiter = commands.add_parser("await", help="wait for a row that matches")
    waiter.add_argument("--container", required=True)
    waiter.add_argument("--db", required=True)
    waiter.add_argument("--out", required=True)
    waiter.add_argument("--controller-bin", default=CONTROLLER_BIN)
    waiter.add_argument("--timeout", type=float, required=True)
    waiter.add_argument("--interval", type=float, default=1.0)
    filters_of(waiter)

    arguments = parser.parse_args(argv[1:])
    filters = {
        "decision": getattr(arguments, "decision", None),
        "model": getattr(arguments, "model", None),
        "after_id": getattr(arguments, "after_id", None),
        "outcome": getattr(arguments, "outcome", None),
        "source": getattr(arguments, "source", None),
    }

    if arguments.command == "snapshot":
        ok, reason = take_snapshot(
            arguments.container, arguments.db, arguments.out, arguments.controller_bin
        )
        if not ok:
            print(reason, file=sys.stderr)
            return 1
        return 0

    if arguments.command == "count":
        count = count_rows(arguments.file, filters)
        if count is None:
            print("the snapshot could not be read", file=sys.stderr)
            return 1
        print(count)
        return 0

    if arguments.command == "max-id":
        print(max_id(arguments.file))
        return 0

    if arguments.command == "tail":
        for row in tail(arguments.file, arguments.limit):
            print(" | ".join("-" if value is None else str(value) for value in row))
        return 0

    count, diagnostics = await_row(
        arguments.container,
        arguments.db,
        arguments.out,
        filters,
        arguments.timeout,
        arguments.interval,
        arguments.controller_bin,
    )
    if count > 0:
        print(count)
        return 0
    print(diagnostics, file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
