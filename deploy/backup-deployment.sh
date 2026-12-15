#!/bin/sh
# Back up the whole managed deployment in one archive: the controller's
# database and the gateway's usage spool, with one manifest that names the
# revisions of the deployment.
#
# The deployment has two persistent stores with one writer each: the
# controller's SQLite holds the decisions, the consumptions, the admissions
# and the accounting, and the gateway's volume holds the pending usage
# events, the reservations and the dead letters. A backup of one of them
# restores an installation whose accounting and whose undelivered events no
# longer describe the same history, so both are taken together.
#
# The consistency boundary is the simplest one there is: the writers are
# stopped for the duration of the backup. The controller's database is
# snapshotted with its own mechanism (VACUUM INTO), so the copy holds every
# committed page, and the spool is copied as it is on the disk. Nothing is
# written while the backup is taken, so the two halves describe the same
# moment.
#
# Usage: deploy/backup-deployment.sh [destination-directory]
#
# The destination defaults to ./backups next to this script. The archive is
# published under its own name and never replaces an earlier one: a recovery
# point that can be replaced by accident is not a recovery point. It is
# published only after it was verified, so the name of the archive appears
# only when the archive is complete.
set -eu

cd "$(dirname "$0")"

dest=${1:-./backups}
mkdir -p "$dest"
dest=$(cd "$dest" && pwd)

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

stamp=$(date +%Y%m%d-%H%M%S)
name="deployment-$stamp-$$.tar.gz"
part="$dest/.$name.part"

# The services that are running now. The backup stops them and starts exactly
# those again: a backup never starts a service the operator did not run.
running=$($DC ps --format '{{.Service}}' 2>/dev/null | grep -E '^(quota-controller|bifrost)$' | sort | tr '\n' ' ')
# A service that is deployed but stopped still owns a volume with a state in
# it, so it is part of the managed deployment even when nobody runs it now.
deployed=$($DC ps -a --format '{{.Service}}' 2>/dev/null | grep -E '^(quota-controller|bifrost)$' | sort | tr '\n' ' ')
if ! echo "$running" | grep -q quota-controller; then
	echo "the controller is not running; start it (docker compose up -d quota-controller)" >&2
	exit 1
fi
# The gateway is part of the managed deployment only when it was deployed.
# A deployment without it has no spool, and the archive says so.
gateway=no
if echo "$deployed" | grep -q bifrost; then
	gateway=yes
fi

# The revisions of the deployment. The controller's revision is the commit it
# was built from, the gateway's is the digest of the image it runs, and the
# configuration is a checksum of the files that describe it: a configuration
# file carries the keys of the providers, so the checksum goes into the
# manifest and the file does not.
revision=unknown
if git -C .. rev-parse --short HEAD >/dev/null 2>&1; then
	revision=$(git -C .. rev-parse HEAD)
fi
image=unknown
digest=unknown
if [ -f bifrost-image.env ]; then
	# shellcheck disable=SC1091
	. ./bifrost-image.env
	image=${BIFROST_IMAGE:-$image}
	digest=${BIFROST_DIGEST:-$digest}
fi
config_files=""
for f in compose.yaml compose.bifrost.override.yaml bifrost-config.source.yaml; do
	if [ -f "$f" ]; then
		config_files="$config_files $f"
	fi
done
# shellcheck disable=SC2086
config_revision=$(sha256sum $config_files | sha256sum | cut -d' ' -f1)

work=$(mktemp -d)

# The two states of a failed backup are kept apart, because they are two
# different things:
#
#   keep_archive: the verified archive could not be published under its own
#     name, so the copy of it is kept for the operator. It is a recovery
#     point that is still good.
#   writers_stopped: the writers of the deployment were stopped for the
#     backup and have to be started again on the state they had. A backup
#     that fails must never leave the deployment down: a deployment that is
#     down is worse than a backup that did not happen.
#
# The two are independent: the archive may be kept while the writers are
# started again, and the writers are started again whatever the failure was.
keep_archive=0
writers_stopped=no
cleanup() {
	status=$?
	if [ "$keep_archive" -eq 0 ]; then
		if ! rm -f "$part"; then
			echo "the temporary archive $part could not be removed" >&2
			status=1
		fi
	fi
	# The temporary directory is removed, but a failure to remove it is
	# reported and does not hide the state of the backup: the status of the
	# backup is the status of the operation itself.
	if ! rm -rf "$work"; then
		echo "the temporary directory $work could not be removed" >&2
		status=1
	fi
	# A backup that failed must not leave the deployment down: the writers are
	# started again on the state they had, whatever the failure was and
	# whether the archive was kept or not. A service that does not come back
	# is reported: the operator has to know that the deployment is not up.
	if [ "$writers_stopped" = yes ]; then
		for svc in $running; do
			if ! $DC up -d "$svc" >/dev/null 2>&1; then
				echo "the service $svc could not be started again" >&2
				status=1
			fi
		done
	fi
	exit $status
}
trap cleanup EXIT

# 1. The consistency boundary: the writers are stopped. The controller is
#    the only writer of its database and the gateway the only writer of its
#    spool, so a backup taken while they run could catch the two halves of
#    the deployment at different moments.
writers_stopped=yes
$DC stop quota-controller >/dev/null
if [ "$gateway" = yes ]; then
	$DC stop bifrost >/dev/null
fi
# The boundary holds only when no writer runs any more. A writer that is
# still up would keep writing to one of the two halves while they are
# copied, and the two halves would describe different moments.
still=$($DC ps --format '{{.Service}}' 2>/dev/null | grep -E '^(quota-controller|bifrost)$' | sort | tr '\n' ' ')
if [ -n "$still" ]; then
	echo "the writers are still running: $still" >&2
	echo "the backup is not a recovery point: the two halves of the deployment would" >&2
	echo "describe different moments. Stop the writers and try again." >&2
	exit 1
fi

# 2. The snapshot of the controller's database. It is taken with the
#    controller's own backup command, so the copy is consistent and
#    self-contained: no -wal or -shm sidecar is needed to restore it.
$DC run --rm --no-deps --user 0 -v "$work:/work" --entrypoint quota-controller \
	quota-controller backup --path /var/lib/quota-router/quota-router.db /work/controller.db

# 3. The spool of the gateway, as it is on the disk. Every file of the
#    directory is taken: a reservation or a dead letter is never discarded by
#    a backup, and the markers of the state are evidence as well.
if [ "$gateway" = yes ]; then
	# The copy is made by the root of the container, so it belongs to the
	# root of the container. The temporary directory belongs to the operator
	# who takes the backup, and the operator has to be able to remove it
	# again: a copy that the operator cannot delete leaves the state of a
	# failed backup behind on every run. The ownership is therefore changed
	# inside the container, where the root of the container may hand the
	# copy to any owner.
	# shellcheck disable=SC2016
	$DC run --rm --no-deps --user 0 -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
		-v "$work:/work" --entrypoint /bin/sh bifrost -c '
		if [ -d /app/data/usage-outbox ]; then
			cp -a /app/data/usage-outbox /work/spool
		else
			mkdir -p /work/spool
		fi
		chown -R "$HOST_UID:$HOST_GID" /work/spool
	'
	# The listing of the records is the gateway own tool, so the counts of
	# the manifest are the counts of the gateway and not a guess of a file
	# name. The listing is required: a gateway that cannot read its own
	# spool cannot say what the spool holds, and an archive whose counts
	# are a guess is not a recovery point. The backup stops here, and the
	# live spool is not touched by the failure.
	if ! $DC run --rm --no-deps -T --user 0 --entrypoint /app/outbox-admin bifrost \
		list --dir /app/data/usage-outbox >"$work/spool-records.json"; then
		echo "the gateway could not list the records of its spool: the backup is not a recovery point" >&2
		exit 1
	fi
	# The archive of a deployment with a gateway carries its spool, even
	# when the spool holds no record: the presence of the spool is not the
	# emptiness of the spool.
	spool_args="--spool /work/spool --spool-records /work/spool-records.json"
else
	# A deployment without a gateway has no spool at all, and the archive
	# says so: there is no directory of a spool and no listing of records.
	# An empty spool of a deployment with a gateway is told apart from it by
	# the presence of the field in the manifest.
	spool_args=""
fi

# 4. The archive. The manifest names the revisions of the deployment, the
#    files of the archive with their checksums and the records of the spool
#    by kind. It carries no secret and no request payload.
# shellcheck disable=SC2086
$DC run --rm --no-deps --user 0 -v "$work:/work" -v "$dest:/dest" \
	--entrypoint quota-controller quota-controller backup-deployment \
	--controller-db /work/controller.db \
	$spool_args \
	--out "/dest/$(basename "$part")" \
	--controller-revision "$revision" \
	--bifrost-image "$image" \
	--bifrost-digest "$digest" \
	--config-revision "$config_revision"

# 4b. The archive was written by the container as root. The recovery point
#     belongs to the operator who took it, and the publication below is a
#     hard link, which the kernel refuses for a file the operator does not
#     own. The ownership is therefore changed inside the container, where the
#     root of the container may hand the file to any owner.
# shellcheck disable=SC2016
$DC run --rm --no-deps --user 0 -v "$dest:/dest" \
	-e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" -e ARCHIVE="$(basename "$part")" \
	--entrypoint sh quota-controller -c 'chown "$HOST_UID:$HOST_GID" "/dest/$ARCHIVE"'

# 5. The archive is verified before it is published. An archive that does not
#    verify is never published under the name an operator would restore
#    from.
$DC run --rm --no-deps --user 0 -v "$dest:/dest" --entrypoint quota-controller \
	quota-controller verify-deployment-backup "/dest/$(basename "$part")"

# 6. The publication, without overwriting. The hard link is the atomic
#    publication: the name appears only once the archive is complete and
#    verified, and it fails when the name is taken.
if ! ln "$part" "$dest/$name" 2>/dev/null; then
	if [ -e "$dest/$name" ]; then
		echo "backup $dest/$name already exists; refusing to overwrite it" >&2
		exit 1
	fi
	keep_archive=1
	echo "backup $dest/$name could not be published: this filesystem does not support" >&2
	echo "hard links. The verified archive is kept at $part." >&2
	exit 1
fi
rm -f "$part"

# 7. The writers are started again. The deployment is left as it was found,
#    with the recovery point next to it.
for svc in $running; do
	if ! $DC up -d --wait "$svc" >/dev/null; then
		echo "the service $svc could not be started again" >&2
		echo "the backup is published, but the deployment is not up: start it by hand" >&2
		exit 1
	fi
done
writers_stopped=no

echo "backup: $dest/$name"
