#!/bin/sh
# Take a consistent backup of the controller's SQLite database and verify it.
#
# The snapshot is taken with VACUUM INTO from inside the controller container,
# so it is consistent while the controller keeps serving, and the file is
# self-contained: no -wal/-shm sidecar is needed to restore it. The controller
# image ships no sqlite3 CLI, so the backup is taken by the controller binary
# itself (the `backup` subcommand) and verified with the same binary
# (`verify-backup`).
#
# Usage: deploy/backup.sh [destination-directory]
#
# The destination defaults to ./backups next to this script. The file is
# written as the invoking user and is the operator's to keep. An existing
# backup is never overwritten: a recovery point that can be replaced by
# accident is not a recovery point.
set -eu

cd "$(dirname "$0")"

dest=${1:-./backups}
mkdir -p "$dest"
dest=$(cd "$dest" && pwd)

stamp=$(date +%Y%m%d-%H%M%S)
name="quota-router-$stamp.db"
container_path="/var/lib/quota-router/$name"

if ! docker compose ps --status running --services 2>/dev/null | grep -qx quota-controller; then
	echo "the controller is not running; start it (docker compose up -d quota-controller)" >&2
	echo "or take the stopped-copy procedure in docs/storage.md" >&2
	exit 1
fi

# A backup is a recovery point: it is never replaced. The name carries the
# second, so two runs in the same second would collide; the destination is
# therefore published with a hard link, which fails if the name is taken. The
# check before the snapshot keeps the collision from costing a snapshot.
if [ -e "$dest/$name" ]; then
	echo "backup $dest/$name already exists; refusing to overwrite it" >&2
	exit 1
fi

# 1. The snapshot, inside the volume, while the controller keeps serving.
docker compose exec -T quota-controller quota-controller backup "$container_path"

# 2. The copy on the host, published without overwriting: the copy lands on a
#    temporary name and is linked to the final one, so the final name appears
#    only complete.
part="$dest/.$name.part"
docker compose cp "quota-controller:$container_path" "$part"
if ! ln "$part" "$dest/$name" 2>/dev/null; then
	# The hard link is the atomic publication: the name appears only once
	# the copy is complete. It fails on a filesystem without hard links, so
	# there the copy is published exclusively instead — the file is created
	# with noclobber, which refuses to touch an existing name.
	if [ -e "$dest/$name" ]; then
		rm -f "$part"
		echo "backup $dest/$name already exists; refusing to overwrite it" >&2
		exit 1
	fi
	if ! (set -C; cat "$part" >"$dest/$name") 2>/dev/null; then
		rm -f "$part"
		echo "backup $dest/$name could not be written; refusing to overwrite it" >&2
		exit 1
	fi
fi
rm -f "$part"

# 3. The snapshot leaves the volume: the volume holds the live database only.
docker compose exec -T quota-controller rm -f "$container_path"

# 4. The host copy is verified, not the one that was in the volume.
docker compose run --rm --user 0 -v "$dest:/backup" \
	--entrypoint quota-controller quota-controller verify-backup "/backup/$name"

echo "backup: $dest/$name"
