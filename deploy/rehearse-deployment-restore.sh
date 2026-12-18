#!/bin/sh
# Rehearse the backup and the restore of the managed deployment (issue #229).
#
# The rehearsal runs the procedure of deploy/backup-deployment.sh and
# deploy/restore-deployment.sh against a deployment of its own: its own
# compose project, its own volumes and its own archives. The deployment of
# the operator is never read and never written.
#
# It is the release rehearsal of the procedure: an operator runs it before a
# release, and CI runs the same script, so the procedure that is proved is
# the procedure that is shipped.
#
# What the rehearsal proves, with deterministic data:
#
#   1. the backup of a running deployment publishes an archive that verifies;
#   2. the manifest names the revisions and the files of the archive and
#      carries no secret;
#   3. the archive holds the whole spool of the gateway: the pending events,
#      the dead letters, the reservations and the markers of it;
#   4. the restore stages the archive and leaves the live database and the
#      live spool alone;
#   5. an incomplete archive is refused and the live state keeps its state;
#   6. the publication replaces the live database and the live spool with the
#      archived ones, so the accounting of the archive and the events of the
#      archive belong to the same moment;
#   7. the publication replays no inference request: the events of the spool
#      are still pending after it.
#
# The gateway of the rehearsal is deployed but not started: the spool of the
# rehearsal holds records that the gateway would deliver, and the delivery
# would take them out of the spool, so the spool is written into the volume
# of the gateway with the tool of the deployment instead. The image is the
# pinned one of the deployment, so the paths and the tool of the gateway are
# the ones of the deployment.
#
# The rehearsal needs the docker daemon and nothing else: the deployment it
# builds is the deployment of the repository.
#
# Usage: deploy/rehearse-deployment-restore.sh
set -eu

cd "$(dirname "$0")"

project=quota-router-rehearsal
token=rehearsal-token
# The rehearsal is a deployment of its own: its own project, its own volumes
# and its own archives. It publishes no port of its own on a fixed number, so
# it runs beside a deployment that is up.
COMPOSE_PROJECT_NAME=$project
export COMPOSE_PROJECT_NAME
# The rehearsal runs the whole managed deployment: the controller and the
# gateway, so the volume of the spool of the gateway is the real one and the
# shell path of the copy and of the publication of the spool is the one that
# ships.
QUOTA_ROUTER_COMPOSE_FILES="-f compose.yaml"
export QUOTA_ROUTER_COMPOSE_FILES
QUOTA_ROUTER_AUTH__TOKEN=$token
export QUOTA_ROUTER_AUTH__TOKEN
# The controller of a deployment refuses to start without the credential of a
# provider it polls, and the deployment of the repository names one provider
# per account. The rehearsal proves the backup and the restore of the stores,
# not the providers, so it carries a credential of its own: the credential of
# the operator is never read by the rehearsal, and the rehearsal never calls
# a provider with it.
MINIMAX_API_KEY=rehearsal-key
export MINIMAX_API_KEY
COMMANDCODE_API_KEY=rehearsal-key
export COMMANDCODE_API_KEY
# An empty published port asks the daemon for a free one.
QUOTA_ROUTER_CONTROLLER_PORT=
export QUOTA_ROUTER_CONTROLLER_PORT

DC="docker compose -f compose.yaml"
work=$(mktemp -d)
cleanup() {
	# The deployment of the rehearsal is thrown away with its volumes: a
	# rehearsal leaves nothing behind, and the volumes of the rehearsal never
	# hold the state of a real deployment.
	$DC down -v --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

fail() {
	echo "rehearsal: $1" >&2
	echo "--- the controller of the rehearsal says ---" >&2
	$DC logs --tail 40 quota-controller >&2 2>/dev/null || true
	exit 1
}

# api prints the address of the controller of the rehearsal. The controller
# is recreated by the backup and by the restore, and the daemon gives a free
# port to every container it creates, so the port is read again before every
# call instead of being remembered.
api() {
	published=$($DC port quota-controller 8080 2>/dev/null | head -1)
	[ -n "$published" ] || return 1
	echo "http://$published"
}

# The API of the controller of the rehearsal. The reports of the usage are
# the deterministic data of the rehearsal: the identity of a report is its
# request id, so the same rehearsal writes the same rows every time.
report() {
	curl -fsS --max-time 30 -X POST "$(api)/v1/usage" \
		-H "Authorization: Bearer $token" \
		-H 'Content-Type: application/json' \
		-d "$1"
}

# usage asks for the history of the usage of the rehearsal and prints it.
usage() {
	curl -fsS --max-time 30 "$(api)/v1/usage" -H "Authorization: Bearer $token"
}

# identity_hash prints the short hash of a request id. It is the part of the
# name of a record of the spool that makes the identity of the event
# verifiable, so the rehearsal writes the names the gateway writes.
identity_hash() {
	printf '%s' "$1" | sha256sum | cut -c1-8
}

# spool lists the files of the spool of the gateway in the volume of the
# rehearsal. It is the state of the volume itself, not a report of it.
spool() {
	$DC run --rm --no-deps --user 0 --entrypoint sh bifrost -c \
		'ls -1 /app/data/usage-outbox 2>/dev/null | sort'
}

# 1. The deployment of the rehearsal. The gateway is created but not started:
#    its volume is the one the rehearsal writes the spool into, and the
#    gateway would deliver the records of the rehearsal and take them out of
#    the spool.
$DC build quota-controller
$DC create bifrost >/dev/null
$DC up -d --wait quota-controller
api >/dev/null || fail "the controller of the rehearsal publishes no port"

# 2. The deterministic data: one usage report of a fixed request id.
report '{"request_id":"rehearsal-1","attempt":1,"provider":"minimax","model":"mm-fast","source":"rehearsal","outcome":"SUCCESS","input_tokens":11,"output_tokens":7,"provenance":"estimated"}' >/dev/null \
	|| fail "the rehearsal could not write its usage report"
usage | grep -q 'rehearsal-1' || fail "the usage report of the rehearsal is not in the history"

# 3. The spool of the rehearsal: a pending event, a dead letter, a
#    reservation and the markers of them. Every kind of the spool is there,
#    so the archive has to carry every kind of it.
pending=rehearsal-pending
dead=rehearsal-dead
reserved=rehearsal-reserved
$DC run --rm --no-deps --user 0 --entrypoint sh bifrost -c "
	set -e
	dir=/app/data/usage-outbox
	mkdir -p \"\$dir\"
	cat >\"\$dir/event-$pending-1-$(identity_hash "$pending").json\" <<'JSON'
{\"request_id\":\"$pending\",\"attempt\":1,\"provider\":\"minimax\",\"model\":\"mm-fast\",\"route_source\":\"rehearsal\",\"source\":\"rehearsal\",\"decision_id\":\"rehearsal-decision\",\"latency_ms\":7,\"outcome\":\"SUCCESS\",\"stream_state\":\"none\"}
JSON
	cat >\"\$dir/dead-$dead-1-$(identity_hash "$dead").json\" <<'JSON'
{\"reason\":\"the controller refused the event for good\",\"event\":{\"request_id\":\"$dead\",\"attempt\":1,\"provider\":\"minimax\",\"model\":\"mm-fast\",\"route_source\":\"rehearsal\",\"source\":\"rehearsal\",\"decision_id\":\"rehearsal-decision\",\"latency_ms\":7,\"outcome\":\"ERROR\",\"stream_state\":\"none\"}}
JSON
	cat >\"\$dir/resv-$reserved-1-$(identity_hash "$reserved").json\" <<'JSON'
{\"request_id\":\"$reserved\",\"attempt\":1,\"attempt_id\":\"rehearsal-attempt\",\"decision_id\":\"rehearsal-decision\",\"provider\":\"minimax\",\"model\":\"mm-fast\",\"reserved_at\":\"2026-01-01T00:00:00Z\"}
JSON
	cat >\"\$dir/released-$reserved-1-$(identity_hash "$reserved").json\" <<'JSON'
{\"reserved_at\":\"2026-01-01T00:00:00Z\",\"released_at\":\"2026-01-01T00:00:01Z\"}
JSON
	printf 'not a record' >\"\$dir/corrupt-quarantined-1-00000000.json\"
" || fail "the rehearsal could not write the spool of the gateway"

live_spool=$(spool)
for record in "event-$pending-1-$(identity_hash "$pending").json" \
	"dead-$dead-1-$(identity_hash "$dead").json" \
	"resv-$reserved-1-$(identity_hash "$reserved").json" \
	"released-$reserved-1-$(identity_hash "$reserved").json" \
	"corrupt-quarantined-1-00000000.json"; do
	echo "$live_spool" | grep -qx "$record" || fail "the spool of the rehearsal holds no $record"
done

# 4. The backup. The script verifies the archive and publishes it under its
#    own name.
sh ./backup-deployment.sh "$work/backups" >/dev/null || fail "the backup of the rehearsal failed"
archive=""
for candidate in "$work"/backups/deployment-*.tar.gz; do
	[ -f "$candidate" ] || continue
	archive=$candidate
	break
done
[ -n "$archive" ] || fail "the backup of the rehearsal published no archive"

# 5. The manifest: it names the revisions of the deployment and the files of
#    the archive, and it carries no secret and no payload.
tar -xzOf "$archive" manifest.json >"$work/manifest.json" || fail "the archive carries no readable manifest"
for field in backup_id created_at revision schema_version digest config files sha256; do
	grep -q "$field" "$work/manifest.json" || fail "the manifest of the archive names no $field"
done
if grep -Eiq 'token|secret|password|api_key|apikey|prompt|completion' "$work/manifest.json"; then
	fail "the manifest of the archive carries something that looks like a secret"
fi
# The archive says that the deployment had a gateway: the presence of the
# spool of the gateway is a fact of its own, and an archive that does not
# say it cannot be told apart from an archive of a deployment without a
# gateway. The controller binary reads the manifest and answers the question
# in so many words: the rehearsal does not read the manifest itself, so the
# rehearsal and the procedure of the restore cannot disagree about it.
spool_presence=$($DC run --rm --no-deps --user 0 -v "$work/backups:/backup:ro" 	--entrypoint quota-controller 	quota-controller verify-deployment-backup --spool-presence "/backup/$(basename "$archive")") \
	|| fail "the controller could not read the archive of the rehearsal"
[ "$spool_presence" = yes ] || fail "the archive of the rehearsal does not say that the deployment had a gateway"

# 6. The archive holds the whole spool of the gateway: the pending event,
#    the dead letter, the reservation and the markers of them. A backup that
#    drops a record of the spool loses an undelivered event.
archived_files=$(tar -tzf "$archive")
for record in "event-$pending-1-$(identity_hash "$pending").json" \
	"dead-$dead-1-$(identity_hash "$dead").json" \
	"resv-$reserved-1-$(identity_hash "$reserved").json" \
	"released-$reserved-1-$(identity_hash "$reserved").json" \
	"corrupt-quarantined-1-00000000.json"; do
	echo "$archived_files" | grep -qx "bifrost/usage-outbox/$record" \
		|| fail "the archive of the rehearsal holds no $record"
done
# The manifest counts the records of the spool by kind, and the counts are
# the counts of the gateway.
grep -Eq '"pending":[[:space:]]*1' "$work/manifest.json" || fail "the manifest counts no pending event of the spool"
grep -Eq '"dead":[[:space:]]*1' "$work/manifest.json" || fail "the manifest counts no dead letter of the spool"
grep -Eq '"reservation":[[:space:]]*1' "$work/manifest.json" || fail "the manifest counts no reservation of the spool"

# 7. The live state moves on after the backup: a second report is written
#    and a record is added to the live spool, so the live database and the
#    live spool describe two different moments.
report '{"request_id":"rehearsal-2","attempt":1,"provider":"minimax","model":"mm-fast","source":"rehearsal","outcome":"SUCCESS"}' >/dev/null \
	|| fail "the rehearsal could not write its second usage report"
usage | grep -q 'rehearsal-2' || fail "the second usage report of the rehearsal is not in the history"
$DC run --rm --no-deps --user 0 --entrypoint sh bifrost -c \
	'printf "later" > /app/data/usage-outbox/event-rehearsal-later-1-00000000.json' \
	|| fail "the rehearsal could not add a record to the live spool"
spool | grep -qx 'event-rehearsal-later-1-00000000.json' \
	|| fail "the live spool of the rehearsal holds no record of its own"

# 8. The restore is staged: the live database and the live spool are not the
#    target of a restore, so the live history still holds both reports and
#    the live spool still holds its own record.
staged=$(sh ./restore-deployment.sh "$archive" | sed -n 's/^staged: //p')
[ -n "$staged" ] || fail "the restore of the rehearsal staged nothing"
usage | grep -q 'rehearsal-2' || fail "the staged restore touched the live database"
[ -f "$staged/controller/quota-router.db" ] || fail "the staged restore holds no database"
[ -d "$staged/bifrost/usage-outbox" ] || fail "the staged restore holds no spool"
spool | grep -qx 'event-rehearsal-later-1-00000000.json' \
	|| fail "the staged restore touched the live spool"
[ -f "$staged/bifrost/usage-outbox/event-$pending-1-$(identity_hash "$pending").json" ] \
	|| fail "the staged restore holds no pending event of the spool"

# 9. An incomplete archive is refused, and the live state keeps its state.
head -c 128 "$archive" >"$work/incomplete.tar.gz"
if sh ./restore-deployment.sh "$work/incomplete.tar.gz" >/dev/null 2>&1; then
	fail "the restore accepted an incomplete archive"
fi
usage | grep -q 'rehearsal-2' || fail "the refused restore touched the live database"
spool | grep -qx 'event-rehearsal-later-1-00000000.json' \
	|| fail "the refused restore touched the live spool"

# 10. The publication: the live database and the live spool are the archived
#     ones, so the report that was written after the backup is gone and the
#     archived ones are there.
sh ./restore-deployment.sh "$archive" --publish >/dev/null || fail "the publication of the restore failed"
usage | grep -q 'rehearsal-1' || fail "the published restore does not hold the archived history"
if usage | grep -q 'rehearsal-2'; then
	fail "the published restore holds a report that was made after the backup"
fi
published_spool=$(spool)
for record in "event-$pending-1-$(identity_hash "$pending").json" \
	"dead-$dead-1-$(identity_hash "$dead").json" \
	"resv-$reserved-1-$(identity_hash "$reserved").json" \
	"released-$reserved-1-$(identity_hash "$reserved").json" \
	"corrupt-quarantined-1-00000000.json"; do
	echo "$published_spool" | grep -qx "$record" || fail "the published spool holds no $record"
done
if echo "$published_spool" | grep -qx 'event-rehearsal-later-1-00000000.json'; then
	fail "the published spool holds a record that was made after the backup"
fi

# 11. The publication replays no inference request: the pending event of the
#     archive is still pending, and the history of the usage holds no row
#     that the archive did not hold.
if ! echo "$published_spool" | grep -qx "event-$pending-1-$(identity_hash "$pending").json"; then
	fail "the publication delivered the events of the spool"
fi
rows=$(usage | grep -c '"request_id"' || true)
[ "$rows" -eq 1 ] || fail "the publication wrote $rows rows of usage, the archive held one"

echo "rehearsal: the backup, the staged restore and the published restore of the deployment behaved as documented"
