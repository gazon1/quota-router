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
#
# The mechanism that ends a child is the shell and the files of /proc. A
# mechanism that has to start a program is slow on a busy machine, and a
# cleanup that is slow outlives the signal that asked for it: the controller
# would stay stopped while the harness waits for a program to start.
HARNESS_CHILD_WRAPPER='import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.setpgid(0, 0)
try:
    os.execvp(sys.argv[1], sys.argv[1:])
except OSError as error:
    sys.stderr.write("%s: %s\n" % (sys.argv[1], error.strerror))
    raise SystemExit(127)'

# The pause between two checks of a group.
#
# The pause is a fraction of a second: a group that ended on the soft signal
# is noticed at once, and the cleanup must not wait a second for it. A shell
# whose sleep cannot count a fraction of a second waits a second instead, and
# the grace is then counted in those pauses.
HARNESS_PAUSE_MS=50
HARNESS_PAUSE_SEC=0.05
if ! sleep 0.05 2>/dev/null; then
	HARNESS_PAUSE_MS=1000
	HARNESS_PAUSE_SEC=1
fi

# The grace of the harness: how long a child gets to end by itself after the
# soft signal, before the kill that cannot be refused is sent to the whole
# group.
HARNESS_GRACE=${HARNESS_GRACE:-5}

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

# The grace of the harness: a number of seconds between 0 and 60.
#
# The whole part and the fraction of a second are left in
# HARNESS_GRACE_WHOLE and HARNESS_GRACE_FRACTION, and the grace in
# milliseconds is left in HARNESS_GRACE_MS. The whole part is read as a
# number, and the arithmetic of the shell reads a leading zero as an octal
# number, so the zeros in front of it are removed first.
harness_grace_read() {
	HARNESS_GRACE_WHOLE=""
	HARNESS_GRACE_FRACTION=""
	HARNESS_GRACE_MS=0
	case "$1" in
	''|*[!0-9.]*) return 1 ;;
	esac
	case "$1" in
	*.*)
		HARNESS_GRACE_WHOLE=${1%%.*}
		HARNESS_GRACE_FRACTION=${1#*.}
		case "$HARNESS_GRACE_FRACTION" in
		''|*[!0-9]*) return 1 ;;
		esac
		;;
	*)
		HARNESS_GRACE_WHOLE=$1
		HARNESS_GRACE_FRACTION=0
		;;
	esac
	while [ "$HARNESS_GRACE_WHOLE" != "0" ]; do
		case "$HARNESS_GRACE_WHOLE" in
		0*) HARNESS_GRACE_WHOLE=${HARNESS_GRACE_WHOLE#0} ;;
		*) break ;;
		esac
	done
	[ -n "$HARNESS_GRACE_WHOLE" ] || HARNESS_GRACE_WHOLE=0
	if [ "$HARNESS_GRACE_WHOLE" -gt 60 ]; then
		return 1
	fi
	if [ "$HARNESS_GRACE_WHOLE" = "60" ]; then
		# Sixty seconds and a fraction is more than sixty seconds.
		harness_fraction_is_zero "$HARNESS_GRACE_FRACTION" || return 1
	elif [ "$HARNESS_GRACE_WHOLE" = "0" ]; then
		# The grace is a fraction of a second: it has to be more than zero.
		harness_fraction_is_zero "$HARNESS_GRACE_FRACTION" && return 1
	fi
	# The fraction of a second, in milliseconds: the digits of the fraction
	# and the zeros that follow them.
	harness_grace_fraction_ms=$(printf '%.3s' "${HARNESS_GRACE_FRACTION}000")
	while [ "${harness_grace_fraction_ms#0}" != "$harness_grace_fraction_ms" ] &&
		[ "${harness_grace_fraction_ms#0}" != "0" ]; do
		harness_grace_fraction_ms=${harness_grace_fraction_ms#0}
	done
	HARNESS_GRACE_MS=$((HARNESS_GRACE_WHOLE * 1000 + harness_grace_fraction_ms))
	return 0
}

# Whether a fraction of a second is zero.
harness_fraction_is_zero() {
	case "$1" in
	*[!0]*) return 1 ;;
	esac
	return 0
}

# The grace of the harness is checked here, where the harness is loaded and
# before anything is started: a grace that never ends would wait for a child
# that ignores the soft signal forever, and the controller would stay stopped
# while the wait never ends. So a grace that cannot bound the wait stops the
# harness here, with a message that says what is wrong.
if ! harness_grace_read "$HARNESS_GRACE"; then
	echo "HARNESS_GRACE must be a number of seconds between 0 and 60, but it is '$HARNESS_GRACE'" >&2
	exit 2
fi

# The fields of a process that follow its command, in HARNESS_FIELDS.
#
# The command of a process may hold a space or a bracket, so the fields after
# it are the ones after the last bracket: the state, the parent and the group.
harness_process() {
	HARNESS_FIELDS=""
	[ -r "/proc/$1/stat" ] || return 1
	harness_line=""
	# The line of /proc has no newline at its end, so the read ends without a
	# line and its status says nothing about the fields that were read.
	read -r harness_line 2>/dev/null <"/proc/$1/stat"
	[ -n "$harness_line" ] || return 1
	HARNESS_FIELDS=${harness_line##*) }
	return 0
}

# Whether a process runs. A dead child is a zombie until it is reaped, and a
# zombie does not run: it ended and nobody has collected it yet.
harness_runs() {
	harness_process "$1" || return 1
	# shellcheck disable=SC2086 # the fields are split on the spaces
	set -- $HARNESS_FIELDS
	[ "$1" != "Z" ]
}

# The group a process leads, in HARNESS_PGID_VALUE.
harness_pgid() {
	HARNESS_PGID_VALUE=""
	harness_process "$1" || return 1
	# shellcheck disable=SC2086 # the fields are split on the spaces
	set -- $HARNESS_FIELDS
	HARNESS_PGID_VALUE=$3
	return 0
}

# The group of the harness itself, in HARNESS_OWN_GROUP.
#
# The group of the harness is never the answer: a signal to it would take the
# harness with it.
harness_own_group() {
	HARNESS_OWN_GROUP=""
	harness_pgid "$$" || return 1
	HARNESS_OWN_GROUP=$HARNESS_PGID_VALUE
	return 0
}

# The processes of a group that still run, in HARNESS_MEMBERS.
#
# The members are the processes of /proc whose group is the one of the child.
# A zombie is not one of them: it ended and nobody has collected it yet.
harness_members() {
	HARNESS_MEMBERS=""
	harness_group_id=$1
	for harness_entry in /proc/[0-9]*; do
		harness_process "${harness_entry#/proc/}" || continue
		# shellcheck disable=SC2086 # the fields are split on the spaces
		set -- $HARNESS_FIELDS
		[ "$1" = "Z" ] && continue
		if [ "$3" = "$harness_group_id" ]; then
			HARNESS_MEMBERS="$HARNESS_MEMBERS ${harness_entry#/proc/}"
		fi
	done
	return 0
}

# The group a child leads, in HARNESS_CHILD_GROUP, once it leads one of its
# own.
#
# The child sets the group itself when it starts, so the read waits for it: a
# child that is still on the way is still on the group of the harness.
harness_child_group() {
	HARNESS_CHILD_GROUP=""
	harness_own_group || return 1
	harness_settle=0
	while [ "$harness_settle" -lt 10 ]; do
		harness_pgid "$1" || return 1
		if [ "$HARNESS_PGID_VALUE" != "$HARNESS_OWN_GROUP" ]; then
			HARNESS_CHILD_GROUP=$HARNESS_PGID_VALUE
			return 0
		fi
		harness_settle=$((harness_settle + 1))
		harness_pause
	done
	return 1
}

# The pause between two checks of a group.
harness_pause() {
	sleep "$HARNESS_PAUSE_SEC" 2>/dev/null || sleep 1
}

# The signal goes to one process.
harness_signal_one() {
	[ -n "$1" ] || return 0
	kill -s "$2" "$1" 2>/dev/null || true
	return 0
}

# The signal goes to every member of a group.
#
# The group is signalled as a group and every member that was found is
# signalled on its own: a shell that cannot signal a group as a group still
# ends what it found, and a member that was not found yet is found by the scan
# that follows.
harness_signal_group() {
	[ -n "$1" ] || return 0
	kill -s "$2" "-$1" 2>/dev/null || true
	for harness_member in $HARNESS_MEMBERS; do
		harness_signal_one "$harness_member" "$2"
	done
	return 0
}

# Whether something of a child is left: the child itself, or a member of the
# group it leads.
#
# The members that were found are watched one by one: a scan of /proc for
# every check of a group is slow on a busy machine, and the members that were
# found are the ones that can still keep the group alive.
harness_left() {
	harness_runs "$1" && return 0
	for harness_known in $HARNESS_MEMBERS; do
		harness_runs "$harness_known" && return 0
	done
	return 1
}

# The wait for a group to end, in HARNESS_GONE.
#
# The grace is counted in pauses: the check of the child and the pause after
# it, until the grace is over. The last check is the one that counts: a child
# that ended in the last pause is gone.
harness_wait_until_gone() {
	HARNESS_GONE=0
	harness_wait_left=$(( $2 / HARNESS_PAUSE_MS ))
	[ "$harness_wait_left" -gt 0 ] || harness_wait_left=1
	while [ "$harness_wait_left" -gt 0 ]; do
		if ! harness_left "$1"; then
			HARNESS_GONE=1
			return 0
		fi
		harness_wait_left=$((harness_wait_left - 1))
		harness_pause
	done
	if ! harness_left "$1"; then
		HARNESS_GONE=1
	fi
	return 0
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
# The answer is "gone" or "alive". The mechanism never fails: a child that
# cannot be reached at all is gone as far as the shell is concerned.
harness_group() {
	harness_what=$1
	harness_pid=$2
	harness_signal=TERM
	harness_grace=$HARNESS_GRACE
	case "$harness_what" in
	kill)
		harness_signal=${3:-$harness_signal}
		harness_grace=${4:-$harness_grace}
		;;
	clean|wait)
		harness_grace=${3:-$harness_grace}
		;;
	esac
	# The grace is a number of seconds: a grace that cannot bound the wait
	# is refused, so that a caller that passes one cannot wait forever.
	if ! harness_grace_read "$harness_grace"; then
		echo "the grace of the harness is not a number of seconds between 0 and 60" >&2
		return 1
	fi
	case "$harness_what" in
	pgid)
		# The group the child leads. The child sets it itself when it starts,
		# so the group is read once the child leads one of its own.
		if harness_child_group "$harness_pid"; then
			echo "$HARNESS_CHILD_GROUP"
		else
			echo "none"
		fi
		return 0
		;;
	wait)
		HARNESS_MEMBERS=""
		harness_wait_until_gone "$harness_pid" "$HARNESS_GRACE_MS"
		if [ "$HARNESS_GONE" = "1" ]; then
			echo "gone"
		else
			echo "alive"
		fi
		return 0
		;;
	clean)
		# What is left of a group whose leader is gone. The soft signal comes
		# first, the group gets a bounded grace, and then the kill that cannot
		# be refused ends what ignored the soft signal.
		harness_clean_group=$harness_pid
		harness_own_group || HARNESS_OWN_GROUP=""
		if [ -z "$harness_clean_group" ] || [ "$harness_clean_group" -le 1 ] ||
			[ "$harness_clean_group" = "$HARNESS_OWN_GROUP" ]; then
			echo "gone"
			return 0
		fi
		harness_members "$harness_clean_group"
		if [ -z "$HARNESS_MEMBERS" ]; then
			echo "gone"
			return 0
		fi
		harness_signal_group "$harness_clean_group" TERM
		harness_wait_until_gone "" "$HARNESS_GRACE_MS"
		if [ "$HARNESS_GONE" != "1" ]; then
			# What ignored the soft signal is ended by the kill that cannot be
			# refused, and the members that appeared in the meantime are found.
			harness_members "$harness_clean_group"
			harness_signal_group "$harness_clean_group" KILL
			harness_wait_until_gone "" "$HARNESS_GRACE_MS"
		fi
		harness_members "$harness_clean_group"
		if [ -n "$HARNESS_MEMBERS" ]; then
			echo "alive"
		else
			echo "gone"
		fi
		return 0
		;;
	esac
	# The group the child leads. The child sets it itself when it starts, so
	# the group is read once the child leads one of its own.
	harness_child_group "$harness_pid" || HARNESS_CHILD_GROUP=""
	harness_own_group || HARNESS_OWN_GROUP=""
	if [ -n "$HARNESS_CHILD_GROUP" ]; then
		if [ "$HARNESS_CHILD_GROUP" -le 1 ] || [ "$HARNESS_CHILD_GROUP" = "$HARNESS_OWN_GROUP" ]; then
			HARNESS_CHILD_GROUP=""
		fi
	fi
	# The members of the group are known before the signal: they are the ones
	# that have to end, and the ones that are watched while they end.
	if [ -n "$HARNESS_CHILD_GROUP" ]; then
		harness_members "$HARNESS_CHILD_GROUP"
	else
		HARNESS_MEMBERS=""
	fi
	harness_signal_group "$HARNESS_CHILD_GROUP" "$harness_signal"
	harness_signal_one "$harness_pid" "$harness_signal"
	harness_wait_until_gone "$harness_pid" "$HARNESS_GRACE_MS"
	if [ "$HARNESS_GONE" != "1" ]; then
		# What ignored the soft signal is ended by the kill that cannot be
		# refused, and the members that appeared in the meantime are found.
		if [ -n "$HARNESS_CHILD_GROUP" ]; then
			harness_members "$HARNESS_CHILD_GROUP"
			harness_signal_group "$HARNESS_CHILD_GROUP" KILL
		fi
		harness_signal_one "$harness_pid" KILL
		harness_wait_until_gone "$harness_pid" "$HARNESS_GRACE_MS"
	fi
	# The answer is read from a fresh scan of /proc: a member that was not
	# found before has to be seen, or the answer would be a guess.
	harness_alive=0
	if [ -n "$HARNESS_CHILD_GROUP" ]; then
		harness_members "$HARNESS_CHILD_GROUP"
		if [ -n "$HARNESS_MEMBERS" ]; then
			harness_alive=1
		fi
	fi
	if [ "$harness_alive" = "0" ] && harness_runs "$harness_pid"; then
		harness_alive=1
	fi
	if [ "$harness_alive" = "1" ]; then
		echo "alive"
	else
		echo "gone"
	fi
	return 0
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
