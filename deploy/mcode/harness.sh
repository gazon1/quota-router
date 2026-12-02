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
HARNESS_CHILD_WRAPPER='import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.setpgid(0, 0)
try:
    os.execvp(sys.argv[1], sys.argv[1:])
except OSError as error:
    sys.stderr.write("%s: %s\n" % (sys.argv[1], error.strerror))
    raise SystemExit(127)'

# The children that may still be running.
HARNESS_CHILDREN=""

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
harness_wait() {
	harness_code=0
	wait "$1" || harness_code=$?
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

# harness_kill <pid>: the child and the group it leads.
#
# The group goes first: the child leads it and everything it started is in
# it. The signal is followed by a bounded wait and by a kill that cannot be
# refused, so a child that ignores the signal does not outlive the harness.
harness_kill() {
	python3 - "$1" <<'PY' 2>/dev/null || true
import os
import signal
import sys
import time

pid = int(sys.argv[1])


def stopped():
    # A child that died is a zombie until the shell reaps it, and a zombie
    # still holds its pid: the state of the process says whether it runs.
    try:
        with open("/proc/%d/stat" % pid, encoding="utf-8") as handle:
            fields = handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return True
    return fields[0] == "Z"


def send(number):
    for target in (-pid, pid):
        try:
            os.kill(target, number)
        except OSError:
            pass


send(signal.SIGTERM)
deadline = time.monotonic() + 5
while time.monotonic() < deadline and not stopped():
    time.sleep(0.1)
if not stopped():
    send(signal.SIGKILL)
PY
	wait "$1" 2>/dev/null || true
	harness_forget "$1"
}

# harness_kill_all: every child the harness still owns.
harness_kill_all() {
	for harness_child in $HARNESS_CHILDREN; do
		harness_kill "$harness_child"
	done
	HARNESS_CHILDREN=""
}
