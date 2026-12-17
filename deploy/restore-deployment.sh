#!/bin/sh
# Restore the managed deployment from an archive of the deployment.
#
# The archive holds the controller's database and the gateway's usage spool,
# so a restore brings back the accounting and the undelivered events of the
# same moment. It is restored into a new place first: the archive is checked,
# the content is written into a directory of its own and both stores are
# verified there. The live volumes are never the target of a restore, and the
# operator decides when the staged copy replaces them.
#
# Usage: deploy/restore-deployment.sh <archive> [--publish]
#
# Without --publish the script verifies the archive and stages it, and prints
# what the operator has to do to publish it. With --publish it runs a
# procedure of three phases:
#
#   A. prepare: the archive is verified, the restore is staged and checked,
#      the writers are stopped and a safety copy of both stores is taken. A
#      failure in this phase changes nothing that is live.
#   B. publish: the two stores are prepared inside their own volumes, checked
#      there and only then put in place of the live ones. The two stores live
#      in two volumes and cannot be renamed at once, so the publication is
#      two moves and the script knows which of them it has done. The stores
#      are checked again once they are in place.
#   C. failure: a publication that failed half way is compensated: both
#      stores are put back the way they were from the safety copies, and the
#      writers are started again only when the compensation was confirmed.
#      When it was not, the writers stay stopped: a deployment that runs with
#      an accounting and a spool that do not belong together is worse than a
#      deployment that is down.
#
# The publication is not atomic and the script does not claim that it is: it
# is a publication in two moves with a compensation, and every failure of it
# is named, so the operator knows which of the two stores was replaced and
# which one was not.
#
# A restore never replays an inference request: the spool holds the usage
# events of the attempts that were made, and the gateway delivers them to the
# controller again, where the delivery is idempotent on (request_id, attempt).
set -eu

cd "$(dirname "$0")"

file=${1:-}
publish=no
for arg in "$@"; do
	if [ "$arg" = "--publish" ]; then
		publish=yes
	fi
done
if [ -z "$file" ]; then
	echo "usage: deploy/restore-deployment.sh <archive> [--publish]" >&2
	exit 2
fi
if [ ! -f "$file" ]; then
	echo "archive $file does not exist" >&2
	exit 1
fi
file=$(cd "$(dirname "$file")" && pwd)/$(basename "$file")
dir=$(dirname "$file")
base=$(basename "$file")

DC="docker compose -f compose.yaml"
if [ -f compose.bifrost.override.yaml ]; then
	DC="$DC -f compose.bifrost.override.yaml"
fi
# A rehearsal runs the procedure against a deployment of its own: it names the
# compose files of that deployment and its own project, so the deployment of
# the operator is never read and never written.
if [ -n "${QUOTA_ROUTER_COMPOSE_FILES:-}" ]; then
	# shellcheck disable=SC2086
	DC="docker compose $QUOTA_ROUTER_COMPOSE_FILES"
fi

# The stamp names the artifacts of this run. The second of the clock is not
# enough of a name: two runs of the procedure in the same second would write
# over the artifacts of each other, and the artifact of a run is the evidence
# of what that run replaced. The stamp therefore carries the process with it,
# and every artifact of the run is named after it.
stamp="$(date +%Y%m%d-%H%M%S)-$$"
stage="${QUOTA_ROUTER_RESTORE_DIR:-$dir}/restore-$stamp"
safety="$stage/pre-restore-$stamp"

# The services that are running now and the services that are deployed. The
# writers are started again on the failure path, and only the ones that were
# running are started: a restore never starts a service the operator did not
# run.
# compose_services names the writers of the deployment: the ones that run
# now, or every one that is deployed when the second argument says so. The
# names come back separated by spaces. A deployment without writers has no
# names, and that is an answer, not a failure.
compose_services() {
	all=$2
	if [ "$all" = yes ]; then
		names=$($DC ps -a --format '{{.Service}}' 2>/dev/null)
	else
		names=$($DC ps --format '{{.Service}}' 2>/dev/null)
	fi
	out=
	for name in $names; do
		case " $name " in
		*" quota-controller "* | *" bifrost "*) out="$out $name" ;;
		esac
	done
	printf '%s' "${out# }"
}

running=$(compose_services "" no)
deployed=$(compose_services "" yes)

# The gateway is part of the managed deployment only when it was deployed. A
# deployment without it has no spool, and the archive of one carries none.
gateway=no
case " $deployed " in
*" bifrost "*) gateway=yes ;;
esac

# The phase of the procedure and what the publication has already touched.
# The exit trap reads them: a failure of the publication is compensated, a
# failure before the publication changed nothing that is live.
phase=prepare
writers_stopped=no
db_replaced=no
spool_replaced=no

# The operation of the procedure that is running. The failure path names it,
# so that the operator knows which operation failed and not only that
# something of the procedure did.
current_step="start"

# The writers were started again after the publication: the failure path does
# not try a second time to start what it could not start once.
restart_done=no

# start_writers starts the services that were running when the procedure
# began. It reports the services it could not start.
start_writers() {
	failed=0
	for svc in $running; do
		if ! $DC up -d "$svc" >/dev/null 2>&1; then
			echo "the service $svc could not be started again" >&2
			failed=1
		fi
	done
	return $failed
}

# rollback puts both stores back the way they were before the publication
# began.
#
# It is the compensation of a publication that failed half way. The two
# stores live in two volumes, so they cannot be renamed at once, and a
# failure between the two moves would otherwise leave an accounting and a
# spool that do not belong together. The safety copies are the only source
# of the state that is put back, and the compensation is checked before the
# writers are started again: a copy that was put back is checked by its
# content and not by its number of files.
rollback() {
	ok=yes
	if [ "$db_replaced" = yes ]; then
		echo "the database of the controller is put back the way it was" >&2
		current_step="rollback-db"
		# shellcheck disable=SC2016
		if ! $DC run --rm --no-deps --user 0 -v "$safety:/safety" -e RESTORE_STEP=rollback-db -e RESTORE_STAMP="$stamp" --entrypoint sh quota-controller -c '
				set -e
				live=/var/lib/quota-router/quota-router.db
				# The copy of the safety copy is written under a name of this
				# run: a name that is fixed would be written over the
				# remains of an earlier run, and those remains are the
				# evidence of what that run put back.
				tmp=/var/lib/quota-router/quota-router.db.rollback-$RESTORE_STAMP
				cp /safety/quota-router.db "$tmp"
				chown 65532:65532 "$tmp"
				chmod 600 "$tmp"
				quota-controller verify-backup "$tmp"
				rm -f "${live}-wal" "${live}-shm"
				mv -f "$tmp" "$live"
			'; then
			ok=no
			echo "the database of the controller could not be put back" >&2
		fi
	fi
	if [ "$spool_replaced" = yes ]; then
		echo "the spool of the gateway is put back the way it was" >&2
		current_step="rollback-spool"
		# shellcheck disable=SC2016
		if ! $DC run --rm --no-deps --user 0 -v "$safety:/safety" -v "$stage:/restore:ro" -e RESTORE_STEP=rollback-spool -e RESTORE_STAMP="$stamp" --entrypoint sh bifrost -c '
				set -e
				. /restore/checksums.sh
				live=/app/data/usage-outbox
				# The spool that was replaced is kept aside under a name of
				# this run. The name is not a fixed one: a fixed name would be
				# removed here, and the spool of an earlier run that was put
				# back is evidence of that run, not scratch of this one.
				failed=/app/data/usage-outbox.failed-$RESTORE_STAMP
				if [ -d "$live" ]; then
					if [ -e "$failed" ]; then
						echo "the evidence of the replaced spool is already there: $failed" >&2
						exit 1
					fi
					mv "$live" "$failed"
				fi
				cp -a /safety/usage-outbox "$live"
				chown -R 1000:0 "$live"
				chmod -R g=rwX "$live"
				a=$(checksums /safety/usage-outbox)
				b=$(checksums "$live")
				if [ "$a" != "$b" ]; then
					echo "the spool does not hold the content of the safety copy" >&2
					exit 1
				fi
			'; then
			ok=no
			echo "the spool of the gateway could not be put back" >&2
		fi
	fi
	[ "$ok" = yes ]
}

# diagnose tells the operator what failed, what is kept and what to do.
diagnose() {
	echo "the restore of $file did not finish" >&2
	echo "the operation that failed: $current_step" >&2
	if [ -n "$safety" ] && [ -d "$safety" ]; then
		echo "the state before the restore is kept at $safety" >&2
	else
		echo "no safety copy of the state before the restore was taken" >&2
	fi
	if [ -d "$stage/staged" ]; then
		echo "the staged copy of the restore is kept at $stage/staged" >&2
	fi
	echo "the writers are stopped on purpose: start them by hand only after the" >&2
	echo "database of the controller and the spool of the gateway agree again" >&2
}

# on_exit is the failure path of the procedure. It depends on the phase: a
# failure before the publication changed nothing that is live, a failure of
# the publication is compensated, and a failure after the publication left
# the two stores in place of each other.
on_exit() {
	status=$?
	trap - EXIT
	if [ "$status" -eq 0 ]; then
		exit 0
	fi
	case "$phase" in
	publish)
		echo "the publication of the restore failed: the deployment is put back the way it was" >&2
		if rollback; then
			echo "the deployment was put back the way it was" >&2
			start_writers || echo "the writers could not be started again; start them by hand" >&2
			exit $status
		fi
		echo "the rollback failed: the writers stay stopped" >&2
		echo "a deployment that runs with an accounting and a spool that do not belong" >&2
		echo "together is worse than a deployment that is down" >&2
		diagnose
		exit 1
		;;
	published)
		echo "the restore is published and the two stores agree with each other" >&2
		if [ "$restart_done" = no ]; then
			start_writers || echo "the writers could not be started again; start them by hand" >&2
		fi
		exit $status
		;;
	*)
		if [ "$writers_stopped" = yes ]; then
			echo "the restore failed before anything was replaced: the writers are started again" >&2
			start_writers || echo "the writers could not be started again; start them by hand" >&2
		fi
		exit $status
		;;
	esac
}
trap on_exit EXIT

# 1. The archive is checked before anything is touched. An archive that is
#    incomplete or corrupt is refused here, and the deployment keeps what it
#    has. The check of the schema is part of it: a backup of a newer
#    controller cannot be read by this build.
current_step="verify-archive"
$DC run --rm --no-deps --user 0 -v "$dir:/backup:ro" -e RESTORE_STEP=verify-archive 	--entrypoint quota-controller 	quota-controller verify-deployment-backup "/backup/$base"

# 1a. The presence of the spool of the gateway in the archive. The manifest
#     of the archive is read by the controller binary, which knows the rule:
#     the manifest of an archive carries its version and says in so many
#     words whether the deployment had a gateway, and an archive of an older
#     controller is refused with the reason of the refusal. The script does
#     not read the manifest itself: a second reader of the manifest is a
#     second rule, and the two rules may disagree about the same archive.
#
#     The answer is asked for once and is used by every step of the
#     procedure, so the steps cannot disagree about what the archive holds.
#
#     The content of the live spool is not looked at: the question is not
#     what the deployment holds now, it is what the archive was taken from.
#     A spool that is empty and a deployment without a gateway look the same
#     in the files of an archive, and a restore that cannot tell them apart
#     either drops the records that arrived after the backup or publishes a
#     spool into a deployment that has no gateway.
current_step="read-spool-presence"
if ! archive_spool=$($DC run --rm --no-deps --user 0 -v "$dir:/backup:ro" -e RESTORE_STEP=read-spool-presence 	--entrypoint quota-controller 	quota-controller verify-deployment-backup --spool-presence "/backup/$base"); then
	echo "the controller of this deployment cannot tell whether the archive" >&2
	echo "carries the usage spool of the gateway: it could not read the archive" >&2
	echo "the restore is refused: the spool of the live gateway and the spool" >&2
	echo "of the archive have to be known to belong together" >&2
	exit 1
fi
case "$archive_spool" in
yes | no) ;;
*)
	echo "the controller of this deployment cannot tell whether the archive" >&2
	echo "carries the usage spool of the gateway: it answered something that is" >&2
	echo "neither yes nor no" >&2
	echo "the restore is refused: the spool of the live gateway and the spool" >&2
	echo "of the archive have to be known to belong together" >&2
	echo "restore the archive with the controller of this repository" >&2
	exit 1
	;;
esac

# 2. The restore goes into a new directory. A directory that exists is never
#    written over: the only copy of a restore is not replaced by it.
if [ -e "$stage" ]; then
	echo "the directory $stage already exists; refusing to write over it" >&2
	exit 1
fi
mkdir -p "$stage"

# The helper that compares two directories by their content. The number of
# the files of a spool is not a proof of their content: a file may be lost
# and another one may come in its place. Every container of the procedure
# reads the same helper, and it is mounted read-only.
cat >"$stage/checksums.sh" <<'HELPER'
# checksums prints the checksum and the path of every file of a directory, in
# a stable order. Two directories that hold the same content print the same
# lines and two directories that do not print different ones.
checksums() {
	dir=$1
	if [ ! -d "$dir" ]; then
		echo "the directory $dir is not there" >&2
		return 1
	fi
	find "$dir" -type f | LC_ALL=C sort | while IFS= read -r file; do
		sum=$(sha256sum "$file")
		sum=${sum%% *}
		printf '%s %s\n' "$sum" "${file#"$dir"/}"
	done
}
HELPER

current_step="stage-restore"
$DC run --rm --no-deps --user 0 -v "$dir:/backup:ro" -v "$stage:/restore" 	-e RESTORE_STEP=stage-restore 	--entrypoint quota-controller quota-controller restore-deployment 	--archive "/backup/$base" --out /restore/staged

# The staged copy was written by the container as root. It belongs to the
# operator who asked for the restore, so the ownership is changed inside the
# container, where the root of the container may hand it to any owner.
current_step="chown-stage"
# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -v "$stage:/restore" 	-e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" -e RESTORE_STEP=chown-stage 	--entrypoint sh quota-controller -c 'chown -R "$HOST_UID:$HOST_GID" /restore'

# 3. The staged controller database is verified with the controller's own
#    tool, the same one that verifies a backup of the database alone.
current_step="verify-staged-db"
$DC run --rm --no-deps --user 0 -v "$stage:/restore" -e RESTORE_STEP=verify-staged-db 	--entrypoint quota-controller 	quota-controller verify-backup /restore/staged/controller/quota-router.db

# 4. The staged spool is listed with the gateway's own tool, so the operator
#    sees the pending events and the dead letters of the archive before they
#    replace the live ones. The listing is for the eye: the archive itself
#    has been checked already, and a listing that fails is not a reason to
#    refuse a restore that is sound.
if [ -d "$stage/staged/bifrost/usage-outbox" ]; then
	current_step="list-staged-spool"
	$DC run --rm --no-deps -T --user 0 -v "$stage:/restore:ro" 		-e RESTORE_STEP=list-staged-spool 		--entrypoint /app/outbox-admin 		bifrost list --dir /restore/staged/bifrost/usage-outbox 		|| echo "the staged spool could not be listed; the archive itself is intact" >&2
fi

echo "staged: $stage/staged"

if [ "$publish" != yes ]; then
	if [ "$archive_spool" = yes ] && [ "$gateway" != yes ]; then
		cat <<EOF

The archive carries the usage spool of the gateway and this deployment has
no gateway. The restore is staged, but it cannot be published here: the
spool would stay in the staged copy.
EOF
	fi
	if [ "$archive_spool" = no ] && [ "$gateway" = yes ]; then
		cat <<EOF

The archive carries no usage spool of the gateway and this deployment has
one. The restore is staged, but it cannot be published here: the archive was
taken from a deployment without a gateway.
EOF
	fi
	cat <<EOF

The restore is staged. The live volumes are untouched.

To publish it, run:

  deploy/restore-deployment.sh $file --publish

The publish takes a safety copy of the current state, stops the writers,
replaces the database of the controller and the spool of the gateway with
the staged ones and starts the writers again. It never replays an inference
request: the spool holds the usage of the attempts that were made, and the
gateway delivers it again, where the delivery is idempotent on
(request_id, attempt).
EOF
	exit 0
fi

# 5. The archive and the deployment have to belong together before the
#    writers are stopped and before anything live is touched. The refusal
#    happens here, so the staged copy and the live volumes are both left as
#    they are.
#
# The two have to match exactly, in both directions. An archive that carries
# the spool of the gateway cannot be published into a deployment that has no
# gateway: the spool would stay in the staged copy, the deployment would run
# with an accounting that describes events it never received, and the
# procedure would report a restore it did not publish. An archive without a
# spool cannot be published into a deployment that has a gateway either: the
# two deployments do not describe the same history, and the records of the
# live spool would be lost.
if [ "$archive_spool" != "$gateway" ]; then
	if [ "$archive_spool" = yes ]; then
		echo "the archive carries the usage spool of the gateway" >&2
		echo "and this deployment has no gateway to publish it to" >&2
		echo "the restore is refused: the spool would stay in the staged copy" >&2
		echo "the staged restore is kept at $stage/staged" >&2
		echo "restore it into a deployment that has the gateway, or take the" >&2
		echo "spool out of the archive by hand" >&2
	else
		echo "the archive carries no usage spool of the gateway" >&2
		echo "and this deployment has a gateway" >&2
		echo "the restore is refused: the archive was taken from a deployment" >&2
		echo "without a gateway, and the two deployments do not describe the" >&2
		echo "same history" >&2
		echo "the staged restore is kept at $stage/staged" >&2
		echo "restore it into a deployment without the gateway, or take the" >&2
		echo "spool of the live gateway out of the way by hand" >&2
	fi
	exit 1
fi

# 6. The writers are stopped. The controller is the only writer of its
#    database and the gateway the only writer of its spool. The safety copy
#    below is taken of a state that nothing writes to any more.
current_step="stop-writers"
for svc in $deployed; do
	$DC stop "$svc" >/dev/null
	writers_stopped=yes
done

# The boundary holds only when no writer runs any more. A writer that is
# still up would keep writing to one of the two stores while they are
# copied, and the copies would not be a state of one moment.
still=$(compose_services "" no)
if [ -n "$still" ]; then
	echo "the writers are still running: $still" >&2
	echo "the restore cannot take a safety copy of a state that is written to" >&2
	exit 1
fi

# 7. The safety copy of the current state. It is not best effort: without it
#    there is nothing to fall back to, so a failure here ends the procedure
#    before anything is replaced. The old state is copied, never moved: the
#    live stores stay where they are until the publication replaces them.
mkdir -p "$safety"
current_step="safety-db"
$DC run --rm --no-deps --user 0 -v "$safety:/safety" -e RESTORE_STEP=safety-db 	--entrypoint quota-controller quota-controller backup 	--path /var/lib/quota-router/quota-router.db /safety/quota-router.db
current_step="verify-safety-db"
$DC run --rm --no-deps --user 0 -v "$safety:/safety" -e RESTORE_STEP=verify-safety-db 	--entrypoint quota-controller 	quota-controller verify-backup /safety/quota-router.db

if [ "$gateway" = yes ]; then
	# The copy of the spool takes every file of it: a reservation and a
	# dead letter are never dropped by a safety copy. The copy is checked
	# against the live spool before the publication begins, and it is
	# checked by its content: the number of the files is not a proof.
	current_step="safety-spool"
	# shellcheck disable=SC2016
	$DC run --rm --no-deps --user 0 -v "$safety:/safety" -v "$stage:/restore:ro" -e RESTORE_STEP=safety-spool 		--entrypoint sh bifrost -c '
			set -e
			. /restore/checksums.sh
			live=/app/data/usage-outbox
			rm -rf /safety/usage-outbox
			if [ ! -d "$live" ]; then
				mkdir -p /safety/usage-outbox
				exit 0
			fi
			cp -a "$live" /safety/usage-outbox
			a=$(checksums "$live")
			b=$(checksums /safety/usage-outbox)
			if [ "$a" != "$b" ]; then
				echo "the safety copy of the spool does not hold the content of the live spool" >&2
				exit 1
			fi
		'
fi

# The safety copies were written by the container as root. They are the
# copies the operator falls back to, so they belong to the operator.
current_step="chown-safety"
# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -v "$safety:/safety" 	-e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" -e RESTORE_STEP=chown-safety 	--entrypoint sh quota-controller -c 'chown -R "$HOST_UID:$HOST_GID" /safety'

# 8. The database is prepared inside the volume of the controller and checked
#    there. The live database is not touched: the copy lands next to it.
current_step="prepare-db"
# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -v "$stage:/restore:ro" -e RESTORE_STEP=prepare-db -e RESTORE_STAMP="$stamp" 	--entrypoint sh quota-controller -c '
		set -e
		# The copy lands under a name of this run: a name that is fixed
		# would be written over the copy an earlier run left behind.
		staged=/var/lib/quota-router/quota-router.db.restore-$RESTORE_STAMP
		cp /restore/staged/controller/quota-router.db "$staged"
		chown 65532:65532 "$staged"
		chmod 600 "$staged"
		quota-controller verify-backup "$staged"
	'

# 9. The spool is prepared inside the volume of the gateway. The copy lands
#    next to the live spool and never over it, and it is checked against the
#    staged one before it is put in place.
if [ "$gateway" = yes ]; then
	current_step="prepare-spool"
	# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -v "$stage:/restore:ro" -e RESTORE_STEP=prepare-spool -e ARCHIVE_SPOOL="$archive_spool" -e RESTORE_STAMP="$stamp" 		--entrypoint sh bifrost -c '
			set -e
			. /restore/checksums.sh
			live=/app/data/usage-outbox
			# The copy lands under a name of this run: a name that is fixed
			# would be removed here, and the copy an earlier run left behind
			# is its evidence.
			staged=/app/data/usage-outbox.restore-$RESTORE_STAMP
			if [ -e "$staged" ]; then
				echo "the prepared spool of this run is already there: $staged" >&2
				exit 1
			fi
			if [ -d /restore/staged/bifrost/usage-outbox ]; then
				cp -a /restore/staged/bifrost/usage-outbox "$staged"
			else
				mkdir -p "$staged"
			fi
			chown -R 1000:0 "$staged"
			chmod -R g=rwX "$staged"
			a=$(checksums /restore/staged/bifrost/usage-outbox 2>/dev/null || true)
			b=$(checksums "$staged")
			if [ "$a" != "$b" ]; then
				echo "the prepared spool does not hold the content of the staged spool" >&2
				exit 1
			fi
			c=$(checksums "$live" 2>/dev/null || true)
			if [ -z "$a" ] && [ -n "$c" ] && [ "$ARCHIVE_SPOOL" != yes ]; then
				echo "the archive carries no spool of the gateway and the live spool holds" >&2
				echo "some records of it: the restore would drop them" >&2
				exit 1
			fi
		'
fi

# 10. The publication. From here on the live state is changed. The two stores
#     live in two volumes and cannot be renamed at once, so the publication is
#     two moves and a failure between them is compensated from the safety
#     copies.
phase=publish

# The publication of the database begins here, so the compensation knows
# that it has to put the database back even if the move below fails half
# way. The compensation is the copy of the safety copy, so it is safe to run
# it on a database that was never touched.
db_replaced=yes
current_step="commit-db"
# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -e RESTORE_STEP=commit-db -e RESTORE_STAMP="$stamp" 	--entrypoint sh quota-controller -c '
		set -e
		live=/var/lib/quota-router/quota-router.db
		staged=/var/lib/quota-router/quota-router.db.restore-$RESTORE_STAMP
		if [ -f "$live" ]; then
			# The state that is replaced is kept under a name of this run,
			# and it is never written over: it is the evidence of what
			# this run replaced.
			if [ -e "${live}.pre-restore-$RESTORE_STAMP" ]; then
				echo "the state before the restore of this run is already there: ${live}.pre-restore-$RESTORE_STAMP" >&2
				exit 1
			fi
			mv "$live" "${live}.pre-restore-$RESTORE_STAMP"
		fi
		mv -f "$staged" "$live"
		# The sidecars of the old database belong to the old database: a
		# restored database never inherits them, and they are removed only
		# after the new database is in place.
		rm -f "${live}-wal" "${live}-shm"
	'

if [ "$gateway" = yes ]; then
	# The publication of the spool begins here, so the compensation knows
	# that it has to put the spool back even if the move below fails half
	# way.
	spool_replaced=yes
	current_step="commit-spool"
	# shellcheck disable=SC2016
	$DC run --rm --no-deps --user 0 -e RESTORE_STEP=commit-spool -e RESTORE_STAMP="$stamp" 		--entrypoint sh bifrost -c '
			set -e
			live=/app/data/usage-outbox
			staged=/app/data/usage-outbox.restore-$RESTORE_STAMP
			if [ -d "$live" ]; then
				if [ -e "${live}.pre-restore-$RESTORE_STAMP" ]; then
					echo "the state before the restore of this run is already there: ${live}.pre-restore-$RESTORE_STAMP" >&2
					exit 1
				fi
				mv "$live" "${live}.pre-restore-$RESTORE_STAMP"
			fi
			mv "$staged" "$live"
			chown -R 1000:0 "$live"
			chmod -R g=rwX "$live"
		'
fi

# 11. The two stores are in place, and they are checked there: a database
#     that does not open and a spool that does not hold the content of the
#     archive are not the state the archive describes. The check happens
#     inside the phase of the publication, so a failure of it is compensated
#     like a failure of the moves themselves.
current_step="verify-live-db"
$DC run --rm --no-deps --user 0 -e RESTORE_STEP=verify-live-db 	--entrypoint quota-controller 	quota-controller verify-backup /var/lib/quota-router/quota-router.db

if [ "$gateway" = yes ]; then
	current_step="verify-live-spool"
	# shellcheck disable=SC2016
	$DC run --rm --no-deps --user 0 -v "$stage:/restore:ro" -e RESTORE_STEP=verify-live-spool 		--entrypoint sh bifrost -c '
			set -e
			. /restore/checksums.sh
			a=$(checksums /restore/staged/bifrost/usage-outbox 2>/dev/null || true)
			b=$(checksums /app/data/usage-outbox 2>/dev/null || true)
			if [ "$a" != "$b" ]; then
				echo "the spool in place does not hold the content of the archive" >&2
				exit 1
			fi
		'
fi

# 12. The two stores are in place and they belong to each other: the
#     deployment may run again.
phase=published
current_step="start-writers"
failed=no
for svc in $running; do
	if ! $DC up -d --wait "$svc" >/dev/null; then
		echo "the service $svc could not be started again" >&2
		failed=yes
	fi
done
restart_done=yes

if [ "$failed" = yes ]; then
	echo "the restore is published; the state before it is kept at $safety" >&2
	echo "the deployment is not up: start it by hand" >&2
	exit 1
fi

echo "restored: $file"
echo "the state before the restore is kept at $safety"
