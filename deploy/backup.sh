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
# written as the invoking user and is the operator's to keep.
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

# 1. The snapshot, inside the volume, while the controller keeps serving.
docker compose exec -T quota-controller quota-controller backup "$container_path"

# 2. The copy on the host.
docker compose cp "quota-controller:$container_path" "$dest/$name"

# 3. The snapshot leaves the volume: the volume holds the live database only.
docker compose exec -T quota-controller rm -f "$container_path"

# 4. The host copy is verified, not the one that was in the volume.
docker compose run --rm --user 0 -v "$dest:/backup" \
	--entrypoint quota-controller quota-controller verify-backup "/backup/$name"

echo "backup: $dest/$name"
