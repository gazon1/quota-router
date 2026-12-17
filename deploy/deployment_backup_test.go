package deploy

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The procedure of the whole deployment (issue #229) is a procedure of the
// operator: the scripts move the two stores of the deployment in and out of
// one archive. The Go half is proved by the integration test of the binary,
// and the scripts are proved here: a script that lost a step, that publishes
// over an existing recovery point or that writes over a live volume would
// fail the build instead of the next person who runs it by hand.

// readScript reads one script of the deployment.
func readScript(t *testing.T, name string) string {
	t.Helper()
	info, err := os.Stat(name)
	require.NoError(t, err, "deploy/%s must exist", name)
	assert.NotZero(t, info.Mode().Perm()&0o111, "deploy/%s must be executable", name)
	raw, err := os.ReadFile(name)
	require.NoError(t, err, "read %s", name)
	return string(raw)
}

// The three scripts of the procedure must be there: without the rehearsal the
// procedure is never exercised, and without the two scripts the archive of the
// deployment is never taken nor restored.
func TestTheDeploymentProcedureHasItsScripts(t *testing.T) {
	for _, name := range []string{"backup-deployment.sh", "restore-deployment.sh", "rehearse-deployment-restore.sh"} {
		readScript(t, name)
	}
}

// The backup of the deployment must go through the controller binary: the
// archive is written, checked and read by the same tool, and a plain copy of
// the files of the volumes is not a consistent backup of the two stores.
func TestTheDeploymentBackupUsesTheBinaryOfTheController(t *testing.T) {
	body := stripComments(readScript(t, "backup-deployment.sh"))
	assert.Contains(t, body, "quota-controller backup-deployment",
		"backup-deployment.sh must take the archive with the controller binary")
	assert.Contains(t, body, "quota-controller verify-deployment-backup",
		"backup-deployment.sh must verify the archive with the controller binary")
	assert.Contains(t, body, "quota-controller backup --path",
		"backup-deployment.sh must take the snapshot of the database with the controller binary")
}

// A recovery point that can be replaced by accident is not a recovery point:
// the archive is published under a name of its own and never over another
// archive.
func TestTheDeploymentBackupNeverReplacesAnArchive(t *testing.T) {
	body := stripComments(readScript(t, "backup-deployment.sh"))
	verify := strings.Index(body, "verify-deployment-backup")
	require.NotEqual(t, -1, verify, "backup-deployment.sh must verify the archive")
	publish := strings.Index(body, "ln \"$part\" \"$dest/$name\"")
	require.NotEqual(t, -1, publish, "backup-deployment.sh must publish the archive with a hard link")
	assert.Less(t, verify, publish,
		"backup-deployment.sh must verify the archive before it publishes it under its name")
	assert.Contains(t, body, "refusing to overwrite",
		"backup-deployment.sh must refuse to replace an archive that is already there")
	assert.NotContains(t, body, "mv \"$part\" \"$dest/$name\"",
		"backup-deployment.sh must not rename the archive into the archive name: a rename replaces an existing archive")
}

// The restore of the deployment must never be the target of the live
// volumes: it writes into a directory of its own, and the publication is the
// operator's decision.
func TestTheDeploymentRestoreStagesAndNeverOverwrites(t *testing.T) {
	body := stripComments(readScript(t, "restore-deployment.sh"))
	assert.Contains(t, body, "quota-controller restore-deployment",
		"restore-deployment.sh must write the archive out with the controller binary")
	assert.Contains(t, body, "refusing to write over it",
		"restore-deployment.sh must refuse to write over a directory that is already there")
	assert.Contains(t, body, "--publish",
		"restore-deployment.sh must let the operator publish the staged restore")
	// The live state is moved aside, not deleted: nothing of the deployment
	// is lost by a restore.
	assert.Contains(t, body, "pre-restore",
		"restore-deployment.sh must keep the state that was there before the restore")
}

// The manifest of an archive is read by the code of the repository and by
// nothing else: a second reader of the manifest in the shell of the
// procedure is a second interpreter of the rules of the manifest, and the
// two of them can disagree about the same archive. The shell of the
// procedure asks the controller binary and takes its answer as it is.
func TestTheShellOfTheProcedureNeverReadsTheManifestOfAnArchive(t *testing.T) {
	for _, name := range []string{"backup-deployment.sh", "restore-deployment.sh"} {
		body := stripComments(readScript(t, name))
		for _, field := range []string{"manifest_version", "spool_present", "manifest.json"} {
			assert.NotContains(t, body, field,
				"%s must not read the field %s of the manifest: the controller binary is the only reader of the manifest",
				name, field)
		}
	}
	// The stand-in of the controller binary of the test is a part of the
	// procedure of the test, and it stands in for the binary of the
	// deployment: it leads the calls to the code of the repository and it
	// does not read the manifest either.
	stub := stripComments(controllerStub)
	for _, field := range []string{"manifest_version", "spool_present", "manifest.json"} {
		assert.NotContains(t, stub, field,
			"the stand-in of the controller binary must not read the field %s of the manifest", field)
	}
	assert.Contains(t, stub, "STUB_CONTROLLER_BINARY",
		"the stand-in of the controller binary must lead the calls to the code of the repository")
}

// The rehearsal is the release rehearsal of the procedure: it must run the
// two scripts of the procedure, and it must run them against a deployment of
// its own, so the deployment of the operator is never touched by a rehearsal.
func TestTheRehearsalRunsTheProcedureAgainstADeploymentOfItsOwn(t *testing.T) {
	body := readScript(t, "rehearse-deployment-restore.sh")
	assert.Contains(t, body, "./backup-deployment.sh",
		"the rehearsal must run the backup script of the deployment")
	assert.Contains(t, body, "./restore-deployment.sh",
		"the rehearsal must run the restore script of the deployment")
	assert.Contains(t, body, "COMPOSE_PROJECT_NAME",
		"the rehearsal must name a compose project of its own")
	assert.Contains(t, body, "down -v",
		"the rehearsal must throw its deployment and its volume away")
	// The rehearsal runs against the whole managed deployment: the volume
	// of the spool of the gateway is the real one, so the shell path of the
	// copy and of the publication of the spool is the one that ships.
	assert.Contains(t, body, "compose.bifrost.override.yaml",
		"the rehearsal must run against the gateway of the deployment")
}

// The procedure of the deployment is a procedure of a shell script, so it is
// proved by running it: the stand-ins below are the containers of the
// deployment of the test, and the volumes of that deployment are the
// directories of the test. The tests decide where a step fails and look at
// the state of the two stores afterwards, so they prove the behaviour of the
// procedure and not the text of the script.

// dockerStub is a stand-in for docker: it runs the commands of the compose
// deployment of the test against the directories of the test. The volumes of
// the deployment are the directories of the test, and the containers are the
// stand-ins of the tools.
const dockerStub = `#!/bin/sh
# A stand-in for docker.
set -u

stub=$(dirname "$0")
log=${STUB_LOG:-/dev/null}
tmp=${STUB_TMP:-/tmp}

printf 'docker %s\n' "$*" >>"$log"

if [ "${1:-}" = compose ]; then
	shift
fi
while [ $# -gt 0 ]; do
	case "$1" in
	-f|--file|-p|--project-name|--profile)
		shift
		shift 2>/dev/null || true
		;;
	-*) shift ;;
	*) break ;;
	esac
done
verb=${1:-}
if [ $# -gt 0 ]; then
	shift
fi

# rewrite_text replaces the paths of the containers with the directories of
# the test, so the script of a container runs against the files of the test.
rewrite_text() {
	text=$1
	# The container paths are replaced by a placeholder first: the directory
	# of the test may hold the text of the path of another container, and the
	# substitution of one must not change the other.
	: >"$tmp/indexed"
	while IFS='|' read -r container host; do
		[ -n "$container" ] || continue
		printf '%s|%s\n' "$container" "$host" >>"$tmp/indexed"
	done <"$tmp/pairs"
	n=0
	while IFS='|' read -r container host; do
		[ -n "$container" ] || continue
		n=$((n + 1))
		text=$(printf '%s\n' "$text" | sed "s|$container|@@$n@@|g")
	done <"$tmp/indexed"
	n=0
	while IFS='|' read -r container host; do
		[ -n "$container" ] || continue
		n=$((n + 1))
		text=$(printf '%s\n' "$text" | sed "s|@@$n@@|$host|g")
	done <"$tmp/indexed"
	printf '%s' "$text"
}

# store_signature prints the content of the two stores of the deployment: the
# checksum of the database of the controller and the checksum of every file of
# the spool of the gateway. A writer that is started is recorded with it, so
# a test can tell whether the two stores belong to the same moment.
store_signature() {
	vol=${STUB_CONTROLLER_VOLUME:-}
	sp=${STUB_BIFROST_VOLUME:-}
	if [ -n "$vol" ] && [ -f "$vol/quota-router.db" ]; then
		db=$(sha256sum "$vol/quota-router.db" | cut -d' ' -f1)
	else
		db=none
	fi
	if [ -n "$sp" ] && [ -d "$sp/usage-outbox" ]; then
		spool=$(find "$sp/usage-outbox" -type f | LC_ALL=C sort | while IFS= read -r f; do
			printf '%s:%s,' "$(basename "$f")" "$(sha256sum "$f" | cut -d' ' -f1)"
		done)
	else
		spool=none
	fi
	printf 'db=%s;spool=%s' "$db" "$spool"
}

case "$verb" in
ps)
	all=no
	for arg in "$@"; do
		if [ "$arg" = "-a" ]; then
			all=yes
		fi
	done
	if [ "$all" = yes ]; then
		printf '%s\n' ${STUB_SERVICES_ALL:-quota-controller bifrost}
	else
		if [ -f "$tmp/running" ]; then
			cat "$tmp/running"
		else
			printf '%s\n' ${STUB_SERVICES:-quota-controller bifrost}
		fi
	fi
	exit 0
	;;
up|stop|down)
	for arg in "$@"; do
		case "$arg" in
		-*) continue ;;
		esac
		printf '%s %s\n' "$verb" "$arg" >>"$tmp/calls"
	done
	# A verb that fails fails before it changes anything: the state of the
	# deployment is the state it was found in.
	if [ "${STUB_FAIL_VERB:-}" = "$verb" ]; then
		echo "the verb $verb failed" >&2
		exit 1
	fi
	for arg in "$@"; do
		case "$arg" in
		-*) continue ;;
		esac
		# The state of the deployment is the state of the running services:
		# a service that was stopped is not running any more, and a service
		# that was started runs again.
		if [ "$verb" = up ]; then
			# A writer that is started is recorded with the content of the
			# two stores it starts with: the deployment must never run with
			# an accounting and a spool of two different moments.
			printf '%s %s %s\n' "$verb" "$arg" "$(store_signature)" >>"$tmp/ups"
		fi
		if [ "$verb" = stop ]; then
			touch "$tmp/running"
			grep -v "^$arg\$" "$tmp/running" >"$tmp/running.next" 2>/dev/null || true
			mv "$tmp/running.next" "$tmp/running"
		elif [ "$verb" = up ]; then
			touch "$tmp/running"
			grep -q "^$arg\$" "$tmp/running" 2>/dev/null || printf '%s\n' "$arg" >>"$tmp/running"
		fi
	done
	exit 0
	;;
run)
	;;
*)
	exit 0
	;;
esac

entry=""
step=""
pairs="$tmp/pairs"
: >"$pairs"
while [ $# -gt 0 ]; do
	case "$1" in
	--rm|--no-deps|-T|--init)
		shift
		;;
	--user|-u)
		shift
		shift 2>/dev/null || true
		;;
	--entrypoint)
		entry=${2:-}
		shift
		shift 2>/dev/null || true
		;;
	--volume|-v)
		mount=${2:-}
		shift
		shift 2>/dev/null || true
		host=${mount%%:*}
		rest=${mount#*:}
		container=${rest%%:*}
		printf '%s|%s\n' "$container" "$host" >>"$pairs"
		;;
	--env|-e)
		env=${2:-}
		shift
		shift 2>/dev/null || true
		name=${env%%=*}
		value=${env#*=}
		export "$name=$value"
		if [ "$name" = RESTORE_STEP ]; then
			step=$value
		fi
		;;
	*) break ;;
	esac
done
if [ $# -gt 0 ]; then
	shift
fi

# The volumes of the deployment are the directories of the test.
printf '%s|%s\n' /var/lib/quota-router "${STUB_CONTROLLER_VOLUME:-}" >>"$pairs"
printf '%s|%s\n' /app/data "${STUB_BIFROST_VOLUME:-}" >>"$pairs"

# A step of the procedure fails when the test says so.
if [ -n "${STUB_FAIL_STEPS:-}" ]; then
	case ",$STUB_FAIL_STEPS," in
	*",$step,"*)
		echo "the step $step failed" >&2
		exit 1
		;;
	esac
fi

PATH=$stub:$PATH
export PATH

# fail_after reports whether the step of the procedure has to fail after it
# did its work: the failure of a step that already changed something is a
# different failure than the failure of a step that changed nothing, and the
# procedure has to compensate the first one.
fail_after() {
	if [ -n "${STUB_FAIL_AFTER_STEPS:-}" ]; then
		case ",$STUB_FAIL_AFTER_STEPS," in
		*",$1,"*)
			echo "the step $1 failed after it did its work" >&2
			return 0 ;;
		esac
	fi
	return 1
}

case "$entry" in
sh|/bin/sh)
	rewritten=$(rewrite_text "${2:-}")
	sh -c "$rewritten"
	status=$?
	fail_after "$step" && exit 1
	exit $status
	;;
quota-controller)
	cmd=${1:-}
	shift
	quota-controller "$cmd" "$@"
	status=$?
	fail_after "$step" && exit 1
	exit $status
	;;
/app/outbox-admin)
	cmd=${1:-}
	shift
	outbox-admin "$cmd" "$@"
	status=$?
	fail_after "$step" && exit 1
	exit $status
	;;
esac
exit 0
`

// controllerStub is a stand-in for the controller binary: the tools of the
// deployment are emulated on the directories of the test.
const controllerStub = `#!/bin/sh
# A stand-in for the controller binary.
set -u

tmp=${STUB_TMP:-/tmp}

# controller runs the controller of the deployment. The stand-in only leads
# the calls to it: the manifest of an archive is read by the code of the
# repository and by nothing else, so that the shell of the procedure and the
# code of the controller cannot disagree about the same archive.
controller() {
	if [ -z "${STUB_CONTROLLER_BINARY:-}" ]; then
		echo "the controller of the deployment is not there" >&2
		exit 1
	fi
	QUOTA_ROUTER_TEST_CONTROLLER=1
	export QUOTA_ROUTER_TEST_CONTROLLER
	exec "$STUB_CONTROLLER_BINARY" "$@"
}

rewrite_path() {
	arg=$1
	while IFS='|' read -r container host; do
		[ -n "$container" ] || continue
		case "$arg" in
		"$container"*) arg=$host${arg#"$container"} ;;
		esac
	done <"$tmp/pairs"
	printf '%s' "$arg"
}

cmd=${1:-}
if [ $# -gt 0 ]; then
	shift
fi

case "$cmd" in
backup)
	target=""
	path=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--path)
			path=$(rewrite_path "$2")
			shift
			shift
			;;
		*)
			target=$(rewrite_path "$1")
			shift
			;;
		esac
	done
	if [ -z "$target" ]; then
		echo "the target of the backup is not named" >&2
		exit 2
	fi
	if [ ! -f "$path" ]; then
		echo "the database $path is not readable" >&2
		exit 1
	fi
	if [ -e "$target" ]; then
		echo "the target $target exists" >&2
		exit 1
	fi
	cp "$path" "$target"
	;;
verify-backup)
	file=$(rewrite_path "${1:-}")
	if [ ! -s "$file" ]; then
		echo "the backup $file is not a usable database" >&2
		exit 1
	fi
	;;
verify-deployment-backup)
	file=""
	spool_only=no
	while [ $# -gt 0 ]; do
		case "$1" in
		--spool-presence)
			spool_only=yes
			shift
			;;
		*)
			file=$(rewrite_path "$1")
			shift
			;;
		esac
	done
	if [ ! -f "$file" ]; then
		echo "the archive $file does not exist" >&2
		exit 1
	fi
	if [ "$spool_only" = yes ]; then
		# The test may say what the binary answers: an answer that is not
		# one of the two words is an answer the procedure cannot use.
		if [ -n "${STUB_SPOOL_PRESENCE:-}" ]; then
			echo "$STUB_SPOOL_PRESENCE"
			exit 0
		fi
		# The answer of the binary: the rule about the manifest is the rule
		# of the code that reads it, and the stand-in does not read the
		# manifest of the archive itself.
		controller verify-deployment-backup --spool-presence "$file"
		exit $?
	fi
	controller verify-deployment-backup "$file"
	exit $?
	;;
restore-deployment)
	archive=""
	out=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--archive)
			archive=$(rewrite_path "$2")
			shift
			shift
			;;
		--out)
			out=$(rewrite_path "$2")
			shift
			shift
			;;
		--spool-records)
			# The listing of the records of the spool is the authority of the
			# gateway on the records it holds. The stand-in of the gateway
			# cannot name the kinds of the records the way the gateway does,
			# and a stand-in that guessed them would make the counts of the
			# manifest a guess. The counts are therefore taken from the names
			# of the files by the code of the controller, and the agreement of
			# the listing with the files is proved by the tests of the binary.
			shift
			shift
			;;
		--controller-revision|--bifrost-image|--bifrost-digest|--config-revision|--backup-id)
			# The revisions of the deployment are of no interest to the
			# procedure of the restore, and the tests of the deployment do not
			# look at them.
			shift
			shift
			;;
		*)
			shift
			;;
		esac
	done
	if [ -e "$out" ]; then
		echo "the directory $out exists" >&2
		exit 1
	fi
	# The archive is written out by the code of the repository: the content
	# that lands on the disk is the content that was checked against the
	# manifest of the archive.
	controller restore-deployment --archive "$archive" --out "$out"
	exit $?
	;;
backup-deployment)
	db=""
	spool=""
	records=""
	out=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--controller-db)
			db=$(rewrite_path "$2")
			shift
			shift
			;;
		--spool)
			spool=$(rewrite_path "$2")
			shift
			shift
			;;
		--spool-records)
			# The listing of the records is the authority of the gateway on the
			# records it holds, and the controller of the deployment reads it:
			# the counts of the manifest are the counts of the gateway.
			records=$(rewrite_path "$2")
			shift
			shift
			;;
		--out)
			out=$(rewrite_path "$2")
			shift
			shift
			;;
		*)
			shift
			;;
		esac
	done
	# The manifest of the archive is written by the code of the repository:
	# the version of the manifest, the presence of the spool and the counts
	# of the records are the rule of the one place that writes them, and a
	# stand-in that wrote a manifest of its own would be a second writer of
	# the format.
	if [ -n "$spool" ]; then
		controller backup-deployment --controller-db "$db" --spool "$spool" --spool-records "$records" --out "$out"
	else
		controller backup-deployment --controller-db "$db" --out "$out"
	fi
	exit $?
	;;
*)
	echo "unknown command $cmd" >&2
	exit 2
	;;
esac
`

// outboxStub is a stand-in for the tool of the gateway: it lists the records
// of the spool, or it fails when the test says so.
const outboxStub = `#!/bin/sh
# A stand-in for the tool of the gateway.
set -u

tmp=${STUB_TMP:-/tmp}

if [ "${STUB_LIST_FAIL:-}" = 1 ]; then
	echo "the spool could not be read" >&2
	exit 1
fi

if [ "${STUB_LIST_EMPTY:-}" = 1 ]; then
	# The tool says nothing: the listing of the records is empty, and the
	# backup has to read it and refuse it.
	printf ''
	exit 0
fi

if [ "${STUB_LIST_INVALID:-}" = 1 ]; then
	# The tool answers something that is not a listing.
	printf '{not a listing'
	exit 0
fi

dir=""
while [ $# -gt 0 ]; do
	case "$1" in
	--dir)
		dir=$2
		shift
		shift
		;;
	*)
		shift
		;;
	esac
done
while IFS='|' read -r container host; do
	[ -n "$container" ] || continue
	case "$dir" in
	"$container"*) dir=$host${dir#"$container"} ;;
	esac
done <"$tmp/pairs"

printf '['
first=yes
dup=no
if [ -d "$dir" ]; then
	for f in "$dir"/*; do
		[ -f "$f" ] || continue
		name=$(basename "$f")
		# The tool of the gateway names the kind of a record the way the
		# gateway names it, and it says nothing about a file that is not a
		# record: the files that are not records are kept by the backup and
		# are not counted as records.
		case "$name" in
		event-*) kind=pending ;;
		dead-*) kind=dead ;;
		resv-*) kind=reservation ;;
		corrupt-*) kind=corrupt ;;
		*) continue ;;
		esac
		if [ -n "${STUB_LIST_KIND:-}" ]; then
			kind=$STUB_LIST_KIND
		fi
		if [ "$first" = yes ]; then
			first=no
		else
			printf ','
		fi
		printf '{"name": "%s", "kind": "%s"}' "$name" "$kind"
		if [ "${STUB_LIST_DUP:-}" = 1 ] && [ "$dup" = no ]; then
			# The listing names a record twice: it cannot be read in one way
			# only, and the backup has to stop there.
			dup=yes
			printf ',{"name": "%s", "kind": "%s"}' "$name" "$kind"
		fi
	done
fi
if [ "${STUB_LIST_OTHER:-}" = 1 ]; then
	# The listing names a record of another spool: the backup would lose it.
	if [ "$first" = yes ]; then
		first=no
	else
		printf ','
	fi
	printf '{"name": "event-9.json", "kind": "pending"}'
fi
printf ']\n'
`

// chownStub is a stand-in for chown: the test does not change the ownership
// of the files it writes.
const chownStub = `#!/bin/sh
exit 0
`

// linkStub is a stand-in for ln: the test can say that the filesystem does
// not support hard links, which is the one failure of the publication that
// leaves a verified archive behind.
const linkStub = `#!/bin/sh
if [ "${STUB_FAIL_PUBLISH:-}" = 1 ]; then
	echo "ln: failed to create hard link: Operation not permitted" >&2
	exit 1
fi
exec /usr/bin/ln "$@"
`

// restoreHarness is a deployment of the test: the two volumes of the
// deployment are directories of the test, the containers are the stand-ins
// above, and the failure of a step of the procedure is decided by the test.
type restoreHarness struct {
	dir        string
	stub       string
	controller string
	bifrost    string
	archive    string
	stage      string
}

// The content of the live stores and of the archive. The two are different,
// so a test can tell which of them is in place.
const (
	archivedDB  = "the archived database"
	liveSpool   = "dead-1.json=the live dead letter|event-1.json=the live event|resv-1.json=the live reservation"
	archived    = "dead-1.json=the archived dead letter|event-1.json=the archived event|resv-1.json=the archived reservation"
	sidecar     = "the write-ahead log"
	sidecarName = "quota-router.db-wal"
)

// liveDB is the content of the database of the controller of the deployment
// of the test.
//
// The database is a real SQLite database, because the controller of the
// deployment takes a snapshot of it with VACUUM INTO and a file that is not
// a database cannot be snapshotted. It is created once for the tests of the
// deployment and copied into the volume of every deployment of the test, so
// that every deployment of the test starts with the same database.
var liveDB string

// liveDatabasePath is the file of the database of the controller of the
// deployment of the test. Every deployment of the test copies it into its
// own volume.
var liveDatabasePath string

// newRestoreHarness builds a deployment of the test: a live controller and a
// live gateway, and an archive of another moment.
func newRestoreHarness(t *testing.T) *restoreHarness {
	t.Helper()
	dir := t.TempDir()
	stub := filepath.Join(dir, "stubs")
	require.NoError(t, os.MkdirAll(stub, 0o700))
	h := &restoreHarness{
		dir:        dir,
		stub:       stub,
		controller: filepath.Join(dir, "controller"),
		bifrost:    filepath.Join(dir, "bifrost"),
		archive:    filepath.Join(dir, "deployment.tar.gz"),
		stage:      filepath.Join(dir, "stage"),
	}
	for name, body := range map[string]string{
		"docker":           dockerStub,
		"quota-controller": controllerStub,
		"outbox-admin":     outboxStub,
		"chown":            chownStub,
		"ln":               linkStub,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(stub, name), []byte(body), 0o755))
	}
	require.NoError(t, os.MkdirAll(h.controller, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(h.bifrost, "usage-outbox"), 0o700))
	require.NoError(t, os.MkdirAll(h.stage, 0o700))
	h.writeLive(t)
	h.writeArchive(t)
	return h
}

// writeLive writes the state of the running deployment.
func (h *restoreHarness) writeLive(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(liveDatabasePath)
	require.NoError(t, err, "the deployment of the test has no database")
	require.NoError(t, os.WriteFile(filepath.Join(h.controller, "quota-router.db"), raw, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(h.controller, sidecarName), []byte(sidecar), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(h.controller, "quota-router.db-shm"), []byte(sidecar), 0o600))
	for _, record := range strings.Split(liveSpool, "|") {
		name, body := splitRecord(record)
		require.NoError(t, os.WriteFile(filepath.Join(h.bifrost, "usage-outbox", name), []byte(body), 0o600))
	}
}

// writeArchive writes the archive of another moment of the deployment.
func (h *restoreHarness) writeArchive(t *testing.T) {
	h.writeArchiveOf(t, archiveWithSpool)
}

// writeArchiveWithoutSpool replaces the archive of the harness with one of a
// deployment that had no gateway: it carries the database alone.
func (h *restoreHarness) writeArchiveWithoutSpool(t *testing.T) {
	t.Helper()
	h.writeArchiveOf(t, archiveWithoutSpool)
}

// archiveKind is the shape of the archive of the test: whether it carries
// the spool of the gateway, and how it says so.
type archiveKind int

const (
	// archiveWithSpool is the archive of a deployment with a gateway whose
	// spool holds records.
	archiveWithSpool archiveKind = iota
	// archiveWithEmptySpool is the archive of a deployment with a gateway
	// whose spool holds no record at all: the spool is there and it is
	// empty.
	archiveWithEmptySpool
	// archiveWithoutSpool is the archive of a deployment without a gateway.
	archiveWithoutSpool
	// archiveWithSpoolOfTheOldFormat is the archive of a deployment with a
	// gateway whose manifest does not say whether it has a spool: the
	// presence of the spool is told by the files of the archive.
	archiveWithSpoolOfTheOldFormat
)

// writeArchiveOf writes an archive of another moment of the deployment, with
// the spool of the gateway or without it, and with the way of saying it that
// the kind names.
func (h *restoreHarness) writeArchiveOf(t *testing.T, kind archiveKind) {
	t.Helper()
	require.NoError(t, os.RemoveAll(h.archive))
	out, err := os.OpenFile(h.archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	write := func(name, body string) {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}

	// The files of the archive and the manifest that names them.
	type archiveEntry struct {
		path string
		body string
	}
	entries := []archiveEntry{{"controller/quota-router.db", archivedDB}}
	switch kind {
	case archiveWithSpool, archiveWithSpoolOfTheOldFormat:
		for _, record := range strings.Split(archived, "|") {
			name, body := splitRecord(record)
			entries = append(entries, archiveEntry{"bifrost/usage-outbox/" + name, body})
		}
	case archiveWithEmptySpool:
		// The spool of the gateway is there and it holds nothing: the
		// manifest says that the deployment had a gateway, and the archive
		// carries no record of it. The directory of the spool is not a part
		// of the archive: an archive of a deployment holds files only, and
		// the restore creates the directory of the spool out of the
		// manifest.
	case archiveWithoutSpool:
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		sum := sha256.Sum256([]byte(e.body))
		parts = append(parts, fmt.Sprintf(`{"path": %q, "size": %d, "sha256": %q}`, e.path, len(e.body), hex.EncodeToString(sum[:])))
	}
	// The manifest of the fixture names the fields a manifest of the
	// version of this build has to name: the version of the manifest, the
	// moment of the backup, the schema of the database and the presence of
	// the gateway. The counts of the records of the spool are a part of the
	// fixture: the code of the repository checks them against the files of
	// the archive, and a fixture whose counts do not agree with its files
	// is refused by it.
	manifest := `{"manifest_version":2,"backup_id":"stub","created_at":"2026-12-16T00:00:00Z",` +
		`"controller":{"revision":"stub","schema_version":0},"files":[` + strings.Join(parts, ",") + `]`
	switch kind {
	case archiveWithoutSpool:
		manifest += `,"spool":{},"spool_present":false`
	case archiveWithSpool:
		manifest += `,"spool":{"dead":1,"pending":1,"reservation":1},"spool_present":true`
	case archiveWithEmptySpool:
		manifest += `,"spool":{},"spool_present":true`
	case archiveWithSpoolOfTheOldFormat:
		// The archive of an older controller: it carries no version and it
		// does not say whether the deployment had a gateway.
		manifest = `{"backup_id":"stub","files":[` + strings.Join(parts, ",") + `]`
	}
	manifest += "}"
	write("manifest.json", manifest)
	for _, e := range entries {
		write(e.path, e.body)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// splitRecord splits a record of the spool into its name and its content.
func splitRecord(record string) (string, string) {
	name, body, _ := strings.Cut(record, "=")
	return name, body
}

// run runs one of the scripts of the procedure against the deployment of the
// test and reports its exit code and its output.
func (h *restoreHarness) run(t *testing.T, script string, args []string, extra []string) (int, string) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	env := append([]string{}, os.Environ()...)
	env = append(env,
		"PATH="+h.stub+":/usr/bin:/bin:/usr/local/bin",
		"STUB_LOG="+filepath.Join(h.dir, "docker.log"),
		"STUB_TMP="+h.dir,
		"STUB_CONTROLLER_BINARY="+controllerBinary(),
		"STUB_CONTROLLER_VOLUME="+h.controller,
		"STUB_BIFROST_VOLUME="+h.bifrost,
		"QUOTA_ROUTER_COMPOSE_FILES=-f compose.yaml",
		"QUOTA_ROUTER_RESTORE_DIR="+h.stage,
	)
	env = append(env, extra...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return code, string(out)
}

// liveDB is the content of the database of the controller.
func (h *restoreHarness) liveDB(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.controller, "quota-router.db"))
	require.NoError(t, err, "the controller holds no database")
	return string(raw)
}

// liveSpool is the content of the spool of the gateway.
func (h *restoreHarness) liveSpool(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.bifrost, "usage-outbox"))
	require.NoError(t, err, "the gateway holds no spool")
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(h.bifrost, "usage-outbox", entry.Name()))
		require.NoError(t, err)
		parts = append(parts, entry.Name()+"="+string(raw))
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// calls are the calls the procedure made to the deployment.
func (h *restoreHarness) calls(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if err != nil {
		return nil
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

// called reports whether the procedure made a call of the given kind.
func (h *restoreHarness) called(t *testing.T, call string) bool {
	t.Helper()
	for _, c := range h.calls(t) {
		if c == call {
			return true
		}
	}
	return false
}

// safetyCopies are the directories the procedure kept the state before the
// restore in.
func (h *restoreHarness) safetyCopies(t *testing.T) []string {
	t.Helper()
	var dirs []string
	entries, err := os.ReadDir(h.stage)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(h.stage, entry.Name()))
		}
	}
	sort.Strings(dirs)
	return dirs
}

// The publication replaces both stores with the archived ones and starts the
// writers again: the deployment runs with the accounting and the spool of the
// same moment.
func TestThePublishedRestoreReplacesBothStores(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)

	require.Equal(t, 0, code, "the publication failed: %s", out)
	assert.Equal(t, archivedDB, h.liveDB(t), "the live database was not replaced")
	assert.Equal(t, archived, h.liveSpool(t), "the live spool was not replaced")
	assert.True(t, h.called(t, "up quota-controller"), "the controller was not started again")
	assert.True(t, h.called(t, "up bifrost"), "the gateway was not started again")
	// The sidecars of the old database are gone: a restored database never
	// inherits the log of the one it replaces.
	assert.NoFileExists(t, filepath.Join(h.controller, sidecarName),
		"the sidecar of the old database was left behind")
	assert.NoFileExists(t, filepath.Join(h.controller, "quota-router.db-shm"),
		"the sidecar of the old database was left behind")
	// The state before the restore is kept: a recovery point that is
	// replaced by the restore is not a recovery point.
	assert.NotEmpty(t, h.safetyCopies(t), "the state before the restore was not kept")
}

// The staged restore does not touch the live stores: the operator decides
// when the staged copy replaces them.
func TestTheStagedRestoreDoesNotTouchTheLiveStores(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive}, nil)

	require.Equal(t, 0, code, "the staging failed: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the staging touched the live database")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the staging touched the live spool")
	assert.False(t, h.called(t, "stop quota-controller"), "the staging stopped the writers")
}

// A restore that cannot take the safety copy of the database changes nothing
// that is live: there is nothing to fall back to, so the procedure stops
// before it replaces anything.
func TestARestoreThatCannotTakeTheSafetyCopyOfTheDatabaseChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=safety-db"})

	require.NotEqual(t, 0, code, "the restore went on without a safety copy: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced without a safety copy")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced without a safety copy")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after a failure that changed nothing")
}

// A restore that cannot take the safety copy of the spool changes nothing
// that is live either.
func TestARestoreThatCannotTakeTheSafetyCopyOfTheSpoolChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=safety-spool"})

	require.NotEqual(t, 0, code, "the restore went on without a safety copy: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced without a safety copy")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced without a safety copy")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after a failure that changed nothing")
}

// A restore that cannot prepare the database in its volume changes nothing
// that is live.
func TestARestoreThatCannotPrepareTheDatabaseChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=prepare-db"})

	require.NotEqual(t, 0, code, "the publication went on without a prepared database: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced without a prepared copy")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced without a prepared copy")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after a failure that changed nothing")
}

// A restore that cannot prepare the spool in its volume changes nothing that
// is live either.
func TestARestoreThatCannotPrepareTheSpoolChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=prepare-spool"})

	require.NotEqual(t, 0, code, "the publication went on without a prepared spool: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced without a prepared copy")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced without a prepared copy")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after a failure that changed nothing")
}

// A publication that fails before it replaces anything leaves the live
// stores as they were.
func TestARestoreThatCannotPublishTheDatabaseChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-db"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced by a publication that failed")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced by a publication that failed")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after a failure that changed nothing")
}

// A publication that replaces the database and fails on the spool leaves an
// accounting and a spool that do not belong together: the procedure puts
// both stores back the way they were and only then starts the writers.
func TestARestoreThatCannotPublishTheSpoolPutsBothStoresBack(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the database was not put back after a failed publication")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the spool was not put back after a failed publication")
	assert.Contains(t, out, "put back the way it was", "the procedure did not say that it put the stores back")
	assert.True(t, h.called(t, "up quota-controller"), "the writers were left stopped after the stores were put back")
	assert.True(t, h.called(t, "up bifrost"), "the writers were left stopped after the stores were put back")
}

// A rollback that fails leaves the deployment stopped: a deployment that runs
// with an accounting and a spool that do not belong together is worse than a
// deployment that is down.
func TestARestoreWhoseRollbackFailsLeavesTheDeploymentStopped(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool,rollback-db"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Contains(t, out, "the writers stay stopped", "the procedure did not say that the writers stay stopped")
	assert.False(t, h.called(t, "up quota-controller"), "the writers were started after a rollback that failed")
	assert.False(t, h.called(t, "up bifrost"), "the writers were started after a rollback that failed")
	// The copies the operator needs are kept, and the procedure says where
	// they are.
	assert.NotEmpty(t, h.safetyCopies(t), "the state before the restore was not kept")
	assert.Contains(t, out, "pre-restore", "the procedure did not say where the copies are kept")
}

// Two restores do not share their copies: the recovery point of the first
// run is still there after the second one.
func TestARestoreKeepsTheRecoveryPointOfTheEarlierRun(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)
	require.Equal(t, 0, code, "the first publication failed: %s", out)
	first := h.safetyCopies(t)
	require.NotEmpty(t, first, "the first run kept no copy")

	code, out = h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)
	require.Equal(t, 0, code, "the second publication failed: %s", out)
	second := h.safetyCopies(t)

	assert.Len(t, second, 2, "the second run did not keep a copy of its own")
	for _, dir := range first {
		assert.DirExists(t, dir, "the second run took the copy of the first one")
	}
}

// A backup of a deployment without a gateway has no spool and no records:
// the listing is empty and the archive is published.
func TestABackupOfADeploymentWithoutAGatewayPublishesAnArchive(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest},
		[]string{"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})

	require.Equal(t, 0, code, "the backup of a deployment without a gateway failed: %s", out)
	archives := publishedArchives(t, dest)
	require.Len(t, archives, 1, "the backup published no archive")
	assert.True(t, h.called(t, "up quota-controller"), "the controller was not started again")
	assert.False(t, h.called(t, "up bifrost"), "the backup started a gateway the deployment does not have")
}

// A gateway that cannot read its own spool cannot say what the spool holds:
// the backup stops, publishes nothing and leaves the deployment as it was.
func TestABackupStopsWhenTheGatewayCannotListItsSpool(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_FAIL=1"})

	require.NotEqual(t, 0, code, "the backup published an archive without the records of the spool: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
	assert.True(t, h.called(t, "up quota-controller"), "the controller was left stopped after a failed backup")
	assert.True(t, h.called(t, "up bifrost"), "the gateway was left stopped after a failed backup")
}

// A backup whose writers cannot be stopped is not a backup: the two halves
// of the deployment would be taken at different moments. The backup stops
// there, publishes nothing and leaves the deployment as it was.
func TestABackupPublishesNothingWhenTheWritersCannotBeStopped(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_FAIL_VERB=stop"})

	require.NotEqual(t, 0, code, "the backup went on without a consistency boundary: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveDB, h.liveDB(t), "the failed backup touched the live database")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the failed backup touched the live spool")
}

// A restore whose writers cannot be stopped changes nothing that is live:
// the safety copy is taken of a state that nothing writes to any more, and
// the procedure stops before it replaces anything.
func TestARestoreThatCannotStopTheWritersChangesNothing(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_VERB=stop"})

	require.NotEqual(t, 0, code, "the restore went on without a consistency boundary: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the live database was replaced without a consistency boundary")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the live spool was replaced without a consistency boundary")
	assert.False(t, h.called(t, "up quota-controller"),
		"the writers were started again after a failure that changed nothing")
}

// publishedArchives are the archives the backup published under their own
// name.
func publishedArchives(t *testing.T, dest string) []string {
	t.Helper()
	entries, err := os.ReadDir(dest)
	if err != nil {
		return nil
	}
	var archives []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tar.gz") {
			archives = append(archives, filepath.Join(dest, entry.Name()))
		}
	}
	return archives
}

// keptParts are the archives a backup kept under the name of a publication
// that did not happen.
func keptParts(t *testing.T, dest string) []string {
	t.Helper()
	entries, err := os.ReadDir(dest)
	if err != nil {
		return nil
	}
	var parts []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".part") {
			parts = append(parts, filepath.Join(dest, entry.Name()))
		}
	}
	sort.Strings(parts)
	return parts
}

// A backup that cannot publish its archive keeps the verified archive and
// gives the writers of the deployment back: the two states are apart from
// each other. The archive of a failed publication is a recovery point the
// operator may still use, and a backup that leaves the deployment down is
// worse than a backup that did not happen.
func TestABackupThatCannotPublishItsArchiveKeepsItAndStartsTheWritersAgain(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")
	require.NoError(t, os.MkdirAll(dest, 0o700))
	// An earlier recovery point: the failed backup must not touch it.
	earlier := filepath.Join(dest, "deployment-earlier.tar.gz")
	require.NoError(t, os.WriteFile(earlier, []byte("the earlier archive"), 0o600))

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_FAIL_PUBLISH=1"})

	require.NotEqual(t, 0, code, "the backup reported success: %s", out)
	assert.Contains(t, out, "The verified archive is kept at",
		"the procedure did not say where the verified archive is kept")
	// The verified archive is kept: it is still a recovery point.
	parts := keptParts(t, dest)
	require.Len(t, parts, 1, "the verified archive was thrown away")
	// The deployment runs again: the writers of a failed backup are started
	// on the state they had, whatever the failure of the backup was.
	assert.True(t, h.called(t, "up quota-controller"),
		"the controller was left stopped after a backup that failed")
	assert.True(t, h.called(t, "up bifrost"),
		"the gateway was left stopped after a backup that failed")
	// The earlier recovery point is untouched, and nothing was published
	// under a name of its own.
	raw, err := os.ReadFile(earlier)
	require.NoError(t, err, "the failed backup threw the earlier archive away")
	assert.Equal(t, "the earlier archive", string(raw), "the failed backup touched the earlier archive")
	assert.Equal(t, []string{earlier}, publishedArchives(t, dest),
		"the failed backup published an archive")
}

// An archive that carries the spool of the gateway cannot be published into
// a deployment that has no gateway: the spool would stay in the staged copy
// and the deployment would run with an accounting that describes events it
// never received. The procedure refuses the publication before the writers
// are stopped, so the live stores keep their state and the staged copy
// stays available.
func TestARestoreOfAnArchiveWithASpoolIntoADeploymentWithoutAGatewayIsRefused(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})

	require.NotEqual(t, 0, code, "the publication went on without a gateway to publish the spool to: %s", out)
	assert.Contains(t, out, "the usage spool of the gateway",
		"the procedure did not say what does not belong together")
	assert.Equal(t, liveDB, h.liveDB(t), "the refused publication replaced the live database")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the refused publication touched the live spool")
	assert.False(t, h.called(t, "stop quota-controller"),
		"the refused publication stopped the writers before it refused")
	// The staged copy stays: the operator may restore it into a deployment
	// that has the gateway.
	entries, err := os.ReadDir(h.stage)
	require.NoError(t, err)
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(h.stage, entry.Name(), "staged")); err == nil {
			found = true
		}
	}
	assert.True(t, found, "the refused publication threw the staged copy away")
}

// A deployment without a gateway and an archive without a spool belong
// together: the restore is published and the deployment runs again.
func TestARestoreOfADeploymentWithoutAGatewayAndAnArchiveWithoutASpoolIsPublished(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveWithoutSpool(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})

	require.Equal(t, 0, code, "the publication of a deployment without a gateway failed: %s", out)
	assert.Equal(t, archivedDB, h.liveDB(t), "the live database was not replaced")
	assert.True(t, h.called(t, "up quota-controller"), "the controller was not started again")
	assert.False(t, h.called(t, "up bifrost"), "the publication started a gateway the deployment does not have")
}

// A deployment with a gateway and an archive without a spool do not belong
// together: the archive was taken from a deployment without a gateway, and
// the records of the live spool would be lost. The publication is refused
// before the writers are stopped, so the live state keeps what it has and
// the writers were never taken down.
func TestARestoreOfADeploymentWithAGatewayAndAnArchiveWithoutASpoolKeepsTheLiveSpool(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveWithoutSpool(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)

	require.NotEqual(t, 0, code, "the publication dropped the records of the live spool: %s", out)
	assert.Contains(t, out, "the archive carries no usage spool of the gateway",
		"the procedure did not say what does not belong together")
	assert.Equal(t, liveDB, h.liveDB(t), "the refused publication replaced the live database")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the refused publication dropped the records of the live spool")
	assert.False(t, h.called(t, "stop quota-controller"),
		"the refused publication stopped the writers before it refused")
	assert.False(t, h.called(t, "up quota-controller"),
		"the refused publication started a writer it had never stopped")
}

// The stores are checked once they are in place: a database that does not
// open and a spool that does not hold the content of the archive are not the
// state the archive describes. A failure of that check is a failure of the
// publication, and it is compensated like one: both stores are put back the
// way they were and the writers are started again.
func TestARestoreWhoseVerificationAfterTheMoveFailsPutsBothStoresBack(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=verify-live-db"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the database was not put back after a failed publication")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the spool was not put back after a failed publication")
	assert.Contains(t, out, "verify-live-db", "the procedure did not name the operation that failed")
	assert.True(t, h.called(t, "up quota-controller"),
		"the writers were left stopped after the stores were put back")
	assert.True(t, h.called(t, "up bifrost"),
		"the writers were left stopped after the stores were put back")
}

// The same holds for the spool: the check of the spool that is in place
// compares the content of the two and not the number of the files.
func TestARestoreWhoseVerificationOfTheSpoolFailsPutsBothStoresBack(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=verify-live-spool"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Equal(t, liveDB, h.liveDB(t), "the database was not put back after a failed publication")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the spool was not put back after a failed publication")
	assert.Contains(t, out, "verify-live-spool", "the procedure did not name the operation that failed")
	assert.True(t, h.called(t, "up quota-controller"),
		"the writers were left stopped after the stores were put back")
}

// The writers that cannot be started again after a publication are named:
// the two stores are in place and they agree with each other, but the
// deployment is not up, and the operator has to know it.
func TestARestoreWhoseServicesCannotBeStartedAgainSaysSo(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_VERB=up"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Contains(t, out, "could not be started again",
		"the procedure did not say that a service is not up")
	assert.Contains(t, out, "start it by hand",
		"the procedure did not say what the operator has to do")
	// The stores are in place and they are the ones of the archive: the
	// publication itself did not fail.
	assert.Equal(t, archivedDB, h.liveDB(t), "the published database was put back without a reason")
	assert.Equal(t, archived, h.liveSpool(t), "the published spool was put back without a reason")
}

// The procedure names the operation that failed: the operator has to know
// which one of the steps of the publication did not happen.
func TestTheRestoreNamesTheOperationThatFailed(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Contains(t, out, "commit-spool", "the procedure did not name the operation that failed")
	assert.Contains(t, out, "put back the way it was",
		"the procedure did not say that it put the stores back")
}

// A rollback that fails is named as well, and the copies the operator needs
// are kept: the state before the restore and the staged copy of the restore.
func TestTheRestoreNamesTheOperationOfAFailedRollback(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool,rollback-db"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Contains(t, out, "rollback-db", "the procedure did not name the operation of the rollback")
	assert.Contains(t, out, "the writers stay stopped",
		"the procedure did not say that the writers stay stopped")
	assert.NotEmpty(t, h.safetyCopies(t), "the state before the restore was not kept")
}

// Only the services that were running before the procedure are started
// again: a restore never starts a service the operator did not run.
func TestARestoreThatFailsStartsOnlyTheServicesThatWereRunning(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool", "STUB_SERVICES=quota-controller"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.True(t, h.called(t, "up quota-controller"),
		"the controller was not started again after the stores were put back")
	assert.False(t, h.called(t, "up bifrost"),
		"the restore started a gateway the deployment was not running")
}

// writerStarts are the starts of the writers of the deployment, each of them
// with the content of the two stores the writer was started with.
func (h *restoreHarness) writerStarts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "ups"))
	if err != nil {
		return nil
	}
	var starts []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			starts = append(starts, line)
		}
	}
	return starts
}

// signature is the content of the two stores of the deployment: the checksum
// of the database of the controller and the checksum of every file of the
// spool of the gateway. It is the same string the stand-in of docker writes
// down when a writer is started.
func signature(t *testing.T, db string, spool string) string {
	t.Helper()
	sum := func(body string) string {
		h := sha256.Sum256([]byte(body))
		return hex.EncodeToString(h[:])
	}
	files := ""
	for _, record := range strings.Split(spool, "|") {
		if record == "" {
			continue
		}
		name, body := splitRecord(record)
		files += name + ":" + sum(body) + ","
	}
	return "db=" + sum(db) + ";spool=" + files
}

// The publication of the two stores is two moves with a compensation, and
// every boundary of it is a failure the operator may meet. The procedure has
// to name the boundary, has to put the two stores back the way they were and
// may only start the writers when the two stores belong to the same moment.
//
// The table below is the whole of the boundaries: the failure before the
// publication changed nothing, the failure between the two moves, the failure
// after the second move, the failures of the checks of the published stores,
// the failure of the compensation itself and the failure of the restart of
// the writers.
func TestThePublicationIsCheckedAtEveryBoundaryOfItsFailure(t *testing.T) {
	liveSig := signature(t, liveDB, liveSpool)
	archivedSig := signature(t, archivedDB, archived)
	mixedDB := signature(t, liveDB, archived)
	mixedSpool := signature(t, archivedDB, liveSpool)

	cases := []struct {
		name string
		env  []string
		// db is the content of the database of the controller afterwards.
		db string
		// spool is the content of the spool of the gateway afterwards.
		spool string
		// step is the operation the procedure has to name.
		step string
		// writers says whether the writers are started again.
		writers bool
	}{
		{
			name:    "the database cannot be prepared",
			env:     []string{"STUB_FAIL_STEPS=prepare-db"},
			db:      liveDB,
			spool:   liveSpool,
			step:    "prepare-db",
			writers: true,
		},
		{
			name:    "the database is replaced and the spool is not",
			env:     []string{"STUB_FAIL_STEPS=commit-spool"},
			db:      liveDB,
			spool:   liveSpool,
			step:    "commit-spool",
			writers: true,
		},
		{
			name:    "the spool is replaced and the failure comes after the move",
			env:     []string{"STUB_FAIL_AFTER_STEPS=commit-spool"},
			db:      liveDB,
			spool:   liveSpool,
			step:    "commit-spool",
			writers: true,
		},
		{
			name:    "the published database does not verify",
			env:     []string{"STUB_FAIL_STEPS=verify-live-db"},
			db:      liveDB,
			spool:   liveSpool,
			step:    "verify-live-db",
			writers: true,
		},
		{
			name:    "the published spool does not verify",
			env:     []string{"STUB_FAIL_STEPS=verify-live-spool"},
			db:      liveDB,
			spool:   liveSpool,
			step:    "verify-live-spool",
			writers: true,
		},
		{
			name:    "the safety copy of the database cannot be put back",
			env:     []string{"STUB_FAIL_STEPS=commit-spool,rollback-db"},
			db:      archivedDB,
			spool:   liveSpool,
			step:    "rollback-db",
			writers: false,
		},
		{
			name:    "the writers cannot be started again",
			env:     []string{"STUB_FAIL_VERB=up"},
			db:      archivedDB,
			spool:   archived,
			step:    "could not be started again",
			writers: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newRestoreHarness(t)

			code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, c.env)

			require.NotEqual(t, 0, code, "the publication reported success: %s", out)
			assert.Contains(t, out, c.step,
				"the procedure did not name the operation that failed")
			// The content of the two stores is the state the procedure left
			// the deployment in, and the two are told apart.
			assert.Equal(t, c.db, h.liveDB(t), "the database of the controller is not the one the procedure left")
			assert.Equal(t, c.spool, h.liveSpool(t), "the spool of the gateway is not the one the procedure left")
			// The copies the operator needs are kept: the state before the
			// restore and the staged copy of the restore.
			assert.NotEmpty(t, h.safetyCopies(t), "the state before the restore was not kept")
			// A writer is only started with two stores of one moment. The
			// mixed moments are the ones the procedure may never let a
			// writer run with, and a writer that could not be started
			// is not a writer that runs.
			started := map[string]int{}
			for _, start := range h.writerStarts(t) {
				fields := strings.Fields(start)
				require.Len(t, fields, 3, "the record of a started writer is unreadable: %s", start)
				started[fields[1]]++
				assert.NotEqual(t, mixedDB, fields[2],
					"a writer was started with the database of one moment and the spool of another")
				assert.NotEqual(t, mixedSpool, fields[2],
					"a writer was started with the spool of one moment and the database of another")
				assert.True(t, fields[2] == liveSig || fields[2] == archivedSig,
					"a writer was started with a state of the deployment that is neither the one before nor the one of the archive: %s", start)
			}
			if c.writers {
				assert.Positive(t, started["quota-controller"],
					"the controller was left stopped although the two stores were put back")
				assert.Positive(t, started["bifrost"],
					"the gateway was left stopped although the two stores were put back")
			} else {
				assert.Zero(t, started["quota-controller"],
					"the controller was started although the two stores do not belong together")
				assert.Zero(t, started["bifrost"],
					"the gateway was started although the two stores do not belong together")
			}
		})
	}
}

// A compensation that could not put the database back leaves the two stores
// of two different moments. The procedure says so and keeps the writers
// stopped: a deployment that runs with an accounting and a spool that do not
// belong together is worse than a deployment that is down.
func TestAFailedCompensationNamesTheInconsistentStoresAndKeepsTheWritersStopped(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_STEPS=commit-spool,rollback-db"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	assert.Contains(t, out, "the rollback failed", "the procedure did not say that the compensation failed")
	assert.Contains(t, out, "the writers stay stopped",
		"the procedure did not say that the writers stay stopped")
	assert.Equal(t, archivedDB, h.liveDB(t),
		"the database of the controller was put back although the compensation failed")
	assert.Equal(t, liveSpool, h.liveSpool(t),
		"the spool of the gateway was not put back")
	assert.NotEmpty(t, h.safetyCopies(t), "the state before the restore was not kept")
}

// volumeNames are the names of a volume of the deployment that begin with the
// given prefix. The volumes of the test are the directories of the test, and
// the artifacts of a run of the procedure are named after it.
func (h *restoreHarness) volumeNames(t *testing.T, dir string, prefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// A run of the procedure keeps the state it replaced under a name of its
// own, and a second run keeps the state it replaced beside it. The evidence
// of the first run is not thrown away by the second one: an operator who
// looks at the volume after two restores still sees what the first one
// replaced.
func TestARestoreKeepsTheEvidenceOfTheEarlierRun(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)
	require.Equal(t, 0, code, "the first publication failed: %s", out)
	first := h.volumeNames(t, h.controller, "quota-router.db.pre-restore-")
	require.Len(t, first, 1, "the first run kept no evidence of the state it replaced")
	body, err := os.ReadFile(filepath.Join(h.controller, first[0]))
	require.NoError(t, err)
	assert.Equal(t, liveDB, string(body), "the evidence of the first run does not hold the state it replaced")

	code, out = h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)
	require.Equal(t, 0, code, "the second publication failed: %s", out)

	second := h.volumeNames(t, h.controller, "quota-router.db.pre-restore-")
	assert.Len(t, second, 2, "the second run threw the evidence of the first one away")
	body, err = os.ReadFile(filepath.Join(h.controller, first[0]))
	require.NoError(t, err)
	assert.Equal(t, liveDB, string(body), "the second run changed the evidence of the first one")
}

// The spool that a compensation put back is kept under a name of the run that
// put it back. A later run does not remove it: the spool that was replaced is
// the evidence of what the deployment ran with before the restore, and it
// belongs to the run that replaced it.
func TestARollbackKeepsTheEvidenceOfTheEarlierRun(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_AFTER_STEPS=commit-spool"})
	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	first := h.volumeNames(t, h.bifrost, "usage-outbox.failed-")
	require.Len(t, first, 1, "the first run kept no evidence of the spool it replaced")
	body, err := os.ReadFile(filepath.Join(h.bifrost, first[0], "event-1.json"))
	require.NoError(t, err)
	assert.Equal(t, "the archived event", string(body),
		"the evidence of the first run does not hold the spool it replaced")

	code, out = h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_AFTER_STEPS=commit-spool"})
	require.NotEqual(t, 0, code, "the publication reported success: %s", out)

	second := h.volumeNames(t, h.bifrost, "usage-outbox.failed-")
	assert.Len(t, second, 2, "the second run threw the evidence of the first one away")
	body, err = os.ReadFile(filepath.Join(h.bifrost, first[0], "event-1.json"))
	require.NoError(t, err)
	assert.Equal(t, "the archived event", string(body),
		"the second run changed the evidence of the first one")
}

// The spool of the gateway that was replaced is kept as well: a rollback
// puts the original state back, and the state it replaced is the evidence of
// what the deployment ran with before the restore.
func TestARollbackKeepsTheSpoolItReplaced(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_FAIL_AFTER_STEPS=commit-spool"})

	require.NotEqual(t, 0, code, "the publication reported success: %s", out)
	kept := h.volumeNames(t, h.bifrost, "usage-outbox.pre-restore-")
	require.Len(t, kept, 1, "the spool that was replaced was not kept")
	body, err := os.ReadFile(filepath.Join(h.bifrost, kept[0], "event-1.json"))
	require.NoError(t, err)
	assert.Equal(t, "the live event", string(body),
		"the spool that was replaced does not hold the content of the live spool")
	// The live spool is the original one again: the rollback put it back.
	assert.Equal(t, liveSpool, h.liveSpool(t), "the rollback did not put the spool back")
}
