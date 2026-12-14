# shellcheck shell=sh
# The long-lived children of the acceptance harness.
#
# Every child runs in the background, leads its own process group and is
# waited for. A shell that waits for a foreground command cannot run its trap
# until that command is over, so an interrupted run would keep running and the
# controller would stay stopped. A background job makes the wait
# interruptible: the signal reaches the harness while it waits for the child.
#
# The child sets the group itself. Job control needs a terminal, and dash
# refuses it without one ("can't access tty"), so on a machine without a
# terminal every child would share the harness's group - and a kill of that
# group would take the harness with it.
#
# The child also takes the default SIGINT: a shell ignores SIGINT in a
# background command when job control is off, and an ignored signal cannot be
# forwarded to the command that has to stop.
#
# What the harness owns: every child it starts, until the child is gone. What
# it ends: the whole group the child leads, so a tool call the child started
# goes with it. A signal that reaches the harness does not reach the child -
# the child leads a group of its own - and the cleanup of the harness ends
# that group itself, before the controller is restored.
HARNESS_CHILD_WRAPPER='import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.setpgid(0, 0)
try:
    os.execvp(sys.argv[1], sys.argv[1:])
except OSError as error:
    sys.stderr.write("%s: %s\n" % (sys.argv[1], error.strerror))
    raise SystemExit(127)'

# How long a child gets to end by itself after the soft signal, before the
# kill that cannot be refused is sent to the whole group.
#
# The value is checked here, where the harness is loaded and before anything
# is started: a grace that never ends would wait for a child that ignores the
# soft signal forever, and the controller would stay stopped while the wait
# never ends. So a grace that cannot bound the wait stops the harness here,
# with a message that says what is wrong.
HARNESS_GRACE=${HARNESS_GRACE:-5}
if ! python3 -c '
import math
import sys

try:
    grace = float(sys.argv[1])
except ValueError:
    sys.exit(1)
sys.exit(0 if math.isfinite(grace) and 0 < grace <= 60 else 1)
' "$HARNESS_GRACE" 2>/dev/null; then
	echo "HARNESS_GRACE must be a number of seconds between 0 and 60, but it is '$HARNESS_GRACE'" >&2
	exit 2
fi

# The children that may still be running.
HARNESS_CHILDREN=""

# The groups that could not be ended. Every entry names the pid of the child
# and the group it leads as "pid/pgid": a group that keeps running has to be
# named, not forgotten, because the cleanup reports it.
HARNESS_UNSTOPPED=""

# harness_start <out> <err> <command...>: the child runs in the background
# and its pid is left in $HARNESS_PID.
harness_start() {
	harness_out=$1
	harness_err=$2
	shift 2
	python3 -c "$HARNESS_CHILD_WRAPPER" "$@" >"$harness_out" 2>"$harness_err" &
	HARNESS_PID=$!
	HARNESS_CHILDREN="$HARNESS_CHILDREN $HARNESS_PID"
}

# harness_wait <pid>: the exit code of the child. The code is the answer, so
# the wait must not end the harness on a non-zero exit.
#
# The group of the child is read before the child is reaped: after the reap
# its pid may belong to another process, and the group of a process that is
# gone cannot be read any more. What is left of the group when the child ends
# by itself is ended after the wait - a leader that exits while a tool call
# it started keeps running would leave that tool call behind.
harness_wait() {
	harness_code=0
	harness_pgid=$(harness_group pgid "$1" 2>/dev/null) || harness_pgid=""
	if [ -z "$harness_pgid" ] || [ "$harness_pgid" = "none" ]; then
		# The child is already gone, so its group cannot be read. The child
		# leads a group of its own, so the group is named by its pid.
		harness_pgid=$1
	fi
	wait "$1" || harness_code=$?
	harness_clean_state=$(harness_group clean "$harness_pgid" "$HARNESS_GRACE" 2>/dev/null) ||
		harness_clean_state="alive"
	if [ "$harness_clean_state" != "gone" ]; then
		# The leader is gone, but its group still runs. The pid cannot be
		# reached any more, so the group is named for the cleanup.
		harness_record_unstopped "$1" "$harness_pgid"
	fi
	harness_forget "$1"
	return $harness_code
}

# harness_run <out> <err> <command...>: the exit code of the child.
harness_run() {
	harness_start "$@"
	harness_wait "$HARNESS_PID"
}

# harness_forget <pid>: the child is gone, so it is not a child any more.
harness_forget() {
	harness_remaining=""
	for harness_known in $HARNESS_CHILDREN; do
		if [ "$harness_known" != "$1" ]; then
			harness_remaining="$harness_remaining $harness_known"
		fi
	done
	HARNESS_CHILDREN="$harness_remaining"
}

# harness_record_unstopped <pid> <pgid>: the group of the child still runs, so
# it is named for whoever cleans up.
harness_record_unstopped() {
	HARNESS_UNSTOPPED="$HARNESS_UNSTOPPED $1/$2"
}

# harness_group <what> <pid> [signal] [seconds]: what is left of a child.
#
# This is the one mechanism that ends a child, and the matrix and the launcher
# both use it, so a child of either is ended the same way.
#
# "kill" ends the child and the group it leads: the soft signal comes first,
# the group gets a bounded grace to end by itself, and then the kill that
# cannot be refused goes to the whole group. The grace is for the group and
# not only for the leader: a leader that died on the soft signal while a tool
# call it started ignored it would leave that tool call behind, and the group
# is the only thing that reaches it.
#
# "clean" ends what is left of a group whose leader is already gone: the soft
# signal comes first, the group gets a bounded grace, and then the kill that
# cannot be refused. Only the group is signalled, never the pid: the leader
# has been reaped, and its pid may belong to another process by now.
#
# "pgid" only reads: it says which group the child leads.
#
# "wait" only watches: it says whether the child ended within the seconds.
#
# The answer is "gone" or "alive". The program never fails: a child that
# cannot be reached at all is gone as far as the shell is concerned.
harness_group() {
	python3 - "$@" <<'PY'
import os
import signal
import sys
import time
import math

what = sys.argv[1]
pid = int(sys.argv[2])
number = signal.SIGTERM
grace = 5.0
if what == "kill":
    number = getattr(signal, "SIG" + sys.argv[3].upper(), signal.SIGTERM)
    grace = float(sys.argv[4])
elif what in ("clean", "wait"):
    grace = float(sys.argv[3])

if not math.isfinite(grace) or not 0 < grace <= 60:
    # A grace that never ends would wait for a child that ignores the soft
    # signal forever: the wait has to be bounded, or the cleanup never ends.
    raise SystemExit("the grace of the harness is not a number of seconds between 0 and 60")


def fields_of(number):
    try:
        with open("/proc/%d/stat" % number, encoding="utf-8") as handle:
            return handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return None


def runs(number):
    # A dead child is a zombie until the shell reaps it, and a zombie still
    # holds its pid: the state of the process says whether it runs.
    fields = fields_of(number)
    return bool(fields) and fields[0] != "Z"


def group_of(number):
    fields = fields_of(number)
    return int(fields[2]) if fields else None


def members(pgid):
    """The processes of the group that still run."""
    alive = []
    try:
        entries = os.listdir("/proc")
    except OSError:
        return alive
    for entry in entries:
        if not entry.isdigit():
            continue
        fields = fields_of(int(entry))
        if not fields or fields[0] == "Z":
            continue
        if int(fields[2]) == pgid:
            alive.append(int(entry))
    return alive


def send(pgid, sig):
    # The group is only signalled when it is not the group of this program:
    # a group that holds the harness would take the harness with it.
    if pgid is not None and pgid > 1 and pgid != os.getpgrp():
        try:
            os.killpg(pgid, sig)
        except OSError:
            pass
    try:
        os.kill(pid, sig)
    except OSError:
        pass


def send_group(pgid, sig):
    """The group alone, without the pid.

    The leader of a cleaned group is gone and its pid may belong to another
    process by now, so only the group is signalled.
    """
    if pgid is None or pgid <= 1 or pgid == os.getpgrp():
        return
    try:
        os.killpg(pgid, sig)
    except OSError:
        pass


def left(pgid):
    """Whether something of the child still runs."""
    if runs(pid):
        return True
    if pgid is None:
        return False
    return bool(members(pgid))


if what == "pgid":
    # The group the child leads. The child sets it itself when it starts, so
    # the group is read once the child leads one of its own.
    settle = time.monotonic() + 0.5
    while time.monotonic() < settle:
        current = group_of(pid)
        if current is None or current != os.getpgrp():
            break
        time.sleep(0.02)
    pgid = group_of(pid)
    if pgid is not None and pgid == os.getpgrp():
        pgid = None
    print(pgid if pgid is not None else "none")
    raise SystemExit(0)

if what == "clean":
    # What is left of a group whose leader is gone. The soft signal comes
    # first, the group gets a bounded grace, and then the kill that cannot be
    # refused ends what ignored the soft signal.
    pgid = pid
    if pgid <= 1 or pgid == os.getpgrp() or not members(pgid):
        print("gone")
        raise SystemExit(0)
    send_group(pgid, signal.SIGTERM)
    deadline = time.monotonic() + grace
    while time.monotonic() < deadline and members(pgid):
        time.sleep(0.05)
    if members(pgid):
        send_group(pgid, signal.SIGKILL)
        deadline = time.monotonic() + grace
        while time.monotonic() < deadline and members(pgid):
            time.sleep(0.05)
    print("gone" if not members(pgid) else "alive")
    raise SystemExit(0)

if what == "wait":
    deadline = time.monotonic() + grace
    while time.monotonic() < deadline:
        if not runs(pid):
            print("gone")
            raise SystemExit(0)
        time.sleep(0.05)
    print("gone" if not runs(pid) else "alive")
    raise SystemExit(0)

# The group the child leads. The child sets it itself when it starts, so the
# group is read once the child leads one of its own.
settle = time.monotonic() + 0.5
while time.monotonic() < settle:
    current = group_of(pid)
    if current is None or current != os.getpgrp():
        break
    time.sleep(0.02)
pgid = group_of(pid)
if pgid is not None and pgid == os.getpgrp():
    pgid = None

send(pgid, number)
deadline = time.monotonic() + grace
while time.monotonic() < deadline and left(pgid):
    time.sleep(0.05)
if left(pgid):
    send(pgid, signal.SIGKILL)
    deadline = time.monotonic() + grace
    while time.monotonic() < deadline and left(pgid):
        time.sleep(0.05)
print("gone" if not left(pgid) else "alive")
PY
}

# harness_wait_for <pid> <seconds>: whether the child ended in that time.
#
# The wait of a shell cannot be bounded, so the child is watched instead. The
# child is a zombie once it ended, and a zombie is reaped at once, so the
# wait of the shell after this one returns immediately.
harness_wait_for() {
	harness_waited=$(harness_group wait "$1" "$2") || harness_waited="alive"
	printf '%s' "$harness_waited"
}

# harness_kill <pid> [signal]: the child and the group it leads.
#
# The group goes first: the child leads it and everything it started is in
# it. The signal is followed by a bounded grace for the whole group and by a
# kill that cannot be refused, so a child that ignores the signal does not
# outlive the harness.
#
# The leader is reaped when it is gone, so the shell that waits for it is not
# left waiting for a process that cannot end.
#
# A group that is still running after the kill is not a success: the child
# stays in the list of the children the harness owns, the group is named, and
# the call fails. A cleanup that cannot say which groups survived is a
# cleanup that cannot be trusted.
harness_kill() {
	harness_kill_signal=${2:-TERM}
	harness_kill_state=$(harness_group kill "$1" "$harness_kill_signal" "$HARNESS_GRACE") ||
		harness_kill_state="alive"
	if [ "$harness_kill_state" = "gone" ]; then
		wait "$1" 2>/dev/null || true
		harness_forget "$1"
		return 0
	fi
	harness_kill_pgid=$(harness_group pgid "$1" 2>/dev/null) || harness_kill_pgid=""
	if [ -z "$harness_kill_pgid" ] || [ "$harness_kill_pgid" = "none" ]; then
		harness_kill_pgid=$1
	fi
	harness_record_unstopped "$1" "$harness_kill_pgid"
	return 1
}

# harness_kill_all: every child the harness still owns.
#
# The children that could not be ended are named in HARNESS_UNSTOPPED and the
# call fails: the groups that keep running are what the caller has to hear
# about before the controller is restored.
harness_kill_all() {
	HARNESS_UNSTOPPED=""
	harness_kill_failed=0
	for harness_child in $HARNESS_CHILDREN; do
		harness_kill "$harness_child" || harness_kill_failed=1
	done
	return $harness_kill_failed
}
