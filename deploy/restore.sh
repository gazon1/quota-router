#!/bin/sh
# Restore the controller's SQLite database from a backup file.
#
# The controller must be stopped: it is the only writer of the database, and a
# running controller would keep writing to the file that is being replaced.
# The restore therefore stops the controller, stages the backup inside the
# controller-db volume, verifies the staged copy, replaces the database with it
# in one atomic move, removes the stale -wal/-shm sidecars of the replaced
# file, hands the file back to the container user (uid 65532) and starts the
# controller again.
#
# Usage: deploy/restore.sh <backup-file>
#
# The backup is verified before the live database is touched, and the staged
# copy is verified again inside the volume: a copy that fails half-way leaves
# the live database as it was.
set -eu

cd "$(dirname "$0")"

file=${1:-}
if [ -z "$file" ]; then
	echo "usage: deploy/restore.sh <backup-file>" >&2
	exit 2
fi
if [ ! -f "$file" ]; then
	echo "backup file $file does not exist" >&2
	exit 1
fi
file=$(cd "$(dirname "$file")" && pwd)/$(basename "$file")
dir=$(dirname "$file")
base=$(basename "$file")

# 1. Verify the backup before it replaces anything.
docker compose run --rm --user 0 -v "$dir:/backup:ro" \
	--entrypoint quota-controller quota-controller verify-backup "/backup/$base"

# 2. Stop the writer.
docker compose stop quota-controller

# 3. Replace the database. The file is staged inside the volume, verified
#    there, and only then moved over the live database: a copy that fails
#    half-way must not leave the live database truncated. The move is a
#    rename inside the volume, so it is atomic — the live database is either
#    the old one or the restored one, never a mixture.
#
#    The stale sidecars of the replaced file would otherwise be replayed over
#    the restored one; they are removed after the rename, and `rm -f` succeeds
#    whether or not they exist.
if ! docker compose run --rm --user 0 -v "$file:/backup/restore.db:ro" --entrypoint sh quota-controller -c '
	set -e
	live=/var/lib/quota-router/quota-router.db
	staged=/var/lib/quota-router/quota-router.db.restore
	cp /backup/restore.db "$staged"
	chown 65532:65532 "$staged"
	chmod 600 "$staged"
	quota-controller verify-backup "$staged"
	mv -f "$staged" "$live"
	chown 65532:65532 "$live"
	chmod 600 "$live"
	rm -f "$live-wal" "$live-shm"
'; then
	# The staged copy failed or did not verify: the live database was never
	# touched. The controller is started again on the database it still has.
	echo "the restore failed; the previous database was left in place" >&2
	docker compose up -d --wait quota-controller
	exit 1
fi

# 4. Start again and show what the controller says.
docker compose up -d --wait quota-controller
docker compose logs --tail 20 quota-controller

echo "restored: $file"
