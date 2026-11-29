#!/bin/sh
# Restore the controller's SQLite database from a backup file.
#
# The controller must be stopped: it is the only writer of the database, and a
# running controller would keep writing to the file that is being replaced.
# The restore therefore stops the controller, replaces the database inside the
# controller-db volume, removes the stale -wal/-shm sidecars of the replaced
# file, hands the file back to the container user (uid 65532) and starts the
# controller again.
#
# Usage: deploy/restore.sh <backup-file>
#
# The backup is verified before the live database is touched.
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

# 3. Replace the database. The stale sidecars of the replaced file would
#    otherwise be replayed over the restored one; `rm -f` succeeds whether or
#    not they exist.
docker compose run --rm --user 0 -v "$file:/backup/restore.db:ro" --entrypoint sh quota-controller -c '
	set -e
	rm -f /var/lib/quota-router/quota-router.db-wal /var/lib/quota-router/quota-router.db-shm
	cp /backup/restore.db /var/lib/quota-router/quota-router.db
	chown 65532:65532 /var/lib/quota-router/quota-router.db
	chmod 600 /var/lib/quota-router/quota-router.db
'

# 4. Start again and show what the controller says.
docker compose up -d --wait quota-controller
docker compose logs --tail 20 quota-controller

echo "restored: $file"
