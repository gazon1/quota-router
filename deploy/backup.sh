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
#
# The backup is published only after it has been verified: the copy lands on a
# temporary name, the temporary copy is verified, and only a copy that passed
# the check gets the backup's own name. A file that failed the check is
# removed and never published.
set -eu

cd "$(dirname "$0")"

dest=${1:-./backups}
mkdir -p "$dest"
dest=$(cd "$dest" && pwd)

stamp=$(date +%Y%m%d-%H%M%S)
name="quota-router-$stamp-$$.db"
container_path="/var/lib/quota-router/$name"

if ! docker compose ps --status running --services 2>/dev/null | grep -qx quota-controller; then
	echo "the controller is not running; start it (docker compose up -d quota-controller)" >&2
	echo "or take the stopped-copy procedure in docs/storage.md" >&2
	exit 1
fi

# A backup is a recovery point: it is never replaced. The name carries the
# second and the process id, so two runs never collide, neither in the
# destination nor in the volume the snapshot is taken in. The publication is
# a hard link, which fails if the name is taken, and the check before the
# snapshot keeps a taken name from costing a snapshot.
if [ -e "$dest/$name" ]; then
	echo "backup $dest/$name already exists; refusing to overwrite it" >&2
	exit 1
fi

# 1. The snapshot, inside the volume, while the controller keeps serving.
docker compose exec -T quota-controller quota-controller backup "$container_path"

# 2. The copy on the host, on a temporary name: the backup's own name appears
#    only when the copy is complete and verified. The name carries the process
#    id as well as the second, so the temporary name is one no other run
#    uses, and the cleanup trap removes it on every path the script leaves by.
part="$dest/.$name.part"
keep=0
cleanup() {
	if [ "$keep" -eq 0 ]; then
		rm -f "$part"
	fi
}
trap cleanup EXIT
docker compose cp "quota-controller:$container_path" "$part"

# 3. The host copy is verified before it is published. A backup that does not
#    verify is never published under the name an operator would restore from,
#    and the temporary copy is removed: a file that failed the check is not a
#    recovery point.
if ! docker compose run --rm --user 0 -v "$dest:/backup" \
	--entrypoint quota-controller quota-controller verify-backup "/backup/$(basename "$part")"; then
	echo "backup $part did not verify; nothing was published" >&2
	exit 1
fi

# 4. The publication, without overwriting. The hard link is the atomic
#    publication: the name appears only once the copy is complete and
#    verified, and it fails when the name is taken — a link never replaces an
#    existing file. A filesystem without hard links cannot publish that way,
#    and then nothing is published at all: a rename would replace a recovery
#    point that appeared in between, which is the one thing a backup must not
#    do. The verified copy is kept, so the operator can move it into place.
if ! ln "$part" "$dest/$name" 2>/dev/null; then
	if [ -e "$dest/$name" ]; then
		echo "backup $dest/$name already exists; refusing to overwrite it" >&2
		exit 1
	fi
	keep=1
	echo "backup $dest/$name could not be published: this filesystem does not support" >&2
	echo "hard links, and a backup is published with one so that it never replaces" >&2
	echo "another one. The verified copy is kept at $part: move it into place by hand." >&2
	exit 1
fi
rm -f "$part"

# 5. The snapshot leaves the volume: the volume holds the live database only.
#    It is removed last, so a run that fails before this point leaves the
#    snapshot in the volume instead of leaving no copy at all: the volume copy
#    and the host copy are the two copies of the backup, and one of them must
#    survive every failure.
docker compose exec -T quota-controller rm -f "$container_path"

echo "backup: $dest/$name"
