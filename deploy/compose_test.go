package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComposeContract guards the #6 acceptance criteria that would otherwise
// regress silently. The assertions are made against the rendered
// deployment: the file of the deployment is an input, the merged document
// is the deployment.
func TestComposeContract(t *testing.T) {
	document := renderedCompose(t, "compose.yaml")
	controller := serviceOf(t, document, "quota-controller")
	gateway := serviceOf(t, document, "bifrost")

	// Values are asserted, not just field presence: issue #6 names 128 MiB for
	// the controller, so a silent raise or drop must fail the build.
	assert.Equal(t, "unless-stopped", controller["restart"], "compose.yaml: the controller restart policy")
	assert.Equal(t, "134217728", fmt.Sprint(controller["mem_limit"]), "compose.yaml: the controller memory limit")
	assert.Equal(t, "0.5", fmt.Sprint(controller["cpus"]), "compose.yaml: the controller cpu limit")
	assert.Equal(t, "unless-stopped", gateway["restart"], "compose.yaml: the gateway restart policy")
	assert.Equal(t, "1073741824", fmt.Sprint(gateway["mem_limit"]), "compose.yaml: the gateway memory limit")
	assert.Equal(t, "2", fmt.Sprint(gateway["cpus"]), "compose.yaml: the gateway cpu limit")
	assert.Contains(t, fmt.Sprint(controller["healthcheck"]), "127.0.0.1:8080/health",
		"compose.yaml: the controller does not probe /health")
	assert.Contains(t, fmt.Sprint(gateway["healthcheck"]), "127.0.0.1:8080/health",
		"compose.yaml: the gateway does not probe its own health")

	// The gateway asks the controller for a decision before every dispatch, so
	// it must not serve a request before the controller answers.
	depends := fmt.Sprint(gateway["depends_on"])
	assert.Contains(t, depends, "quota-controller",
		"compose.yaml: the gateway does not depend on the controller")
	assert.Contains(t, depends, "service_healthy",
		"compose.yaml: the gateway does not wait for a healthy controller")
	// The proxy of the old baseline is gone: the deployment is the controller
	// and the gateway, and nothing else.
	assert.NotContains(t, document["services"], "litellm",
		"compose.yaml: the deployment still brings the LiteLLM proxy up")
	// A complete digest, not just the "sha256:" prefix: a truncated digest is
	// an invalid reference that would only fail at run time.
	digest := regexp.MustCompile(`quota-router-bifrost:[^@]+@sha256:[0-9a-f]{64}\b`)
	assert.True(t, digest.MatchString(fmt.Sprint(gateway["image"])),
		"compose.yaml: the gateway image is not pinned by a full tag@sha256:<64 hex> digest")
	ports := listOf(gateway["ports"])
	require.Len(t, ports, 1, "compose.yaml: the gateway must publish exactly one host port")
	port := mapOf(ports[0])
	assert.Equal(t, "127.0.0.1", port["host_ip"], "compose.yaml: the gateway must publish on the loopback")
	assert.Equal(t, "8081", port["published"], "compose.yaml: the gateway must publish exactly 127.0.0.1:8081:8080")
	// The controller publishes the routing API for an agent on the host
	// (issue #76), and only on loopback: the API answers route decisions and
	// takes usage reports. A published "8080:8080" would expose both to the
	// network, so the mapping must name the loopback address.
	ports = listOf(controller["ports"])
	require.Len(t, ports, 1, "compose.yaml: quota-controller must publish exactly one host port")
	port = mapOf(ports[0])
	assert.Equal(t, "127.0.0.1", port["host_ip"], "compose.yaml: quota-controller must publish on the loopback")
	assert.Equal(t, "8080", port["published"], "compose.yaml: quota-controller must publish 127.0.0.1:8080:8080")

	// The two stores of the deployment survive a restart of the containers:
	// the database of the controller and the spool of the usage events.
	assert.Contains(t, fmt.Sprint(controller["volumes"]), "controller-db",
		"compose.yaml: the controller has no durable volume")
	assert.Contains(t, fmt.Sprint(gateway["volumes"]), "bifrost-data",
		"compose.yaml: the gateway has no durable volume")
	// The root filesystem of the gateway is read-only, so it needs a writable
	// temporary directory of its own.
	assert.Contains(t, fmt.Sprint(gateway["tmpfs"]), "/tmp",
		"compose.yaml: the gateway has no writable temporary directory")
}

// TestComposeMapsTheCanonicalCredentials guards the one canonical name per
// provider (issue #269): the operator writes one name into the secrets file
// and the deployment maps it to the name each container reads.
func TestComposeMapsTheCanonicalCredentials(t *testing.T) {
	raw, err := os.ReadFile("compose.yaml")
	require.NoError(t, err, "read compose.yaml")
	compose := string(raw)

	for _, provider := range []string{"MINIMAX", "COMMANDCODE"} {
		canonical := fmt.Sprintf("${%s_API_KEY:-}", provider)
		assert.Contains(t, compose, fmt.Sprintf("QUOTA_ROUTER_PROVIDERS__%s__API_KEY: %s", provider, canonical),
			"compose.yaml: the controller does not read the canonical credential of %s", provider)
		assert.Contains(t, compose, fmt.Sprintf("%s_API_KEY_A: %s", provider, canonical),
			"compose.yaml: the gateway does not read the canonical credential of %s", provider)
		// A second account is named explicitly: the suffix is part of the name.
		assert.Contains(t, compose, fmt.Sprintf("%s_API_KEY_B: ${%s_API_KEY_B:-}", provider, provider),
			"compose.yaml: the gateway does not read the second account of %s", provider)
	}

	// The controller reads the catalogue of the deployment from the same file
	// the gateway configuration is projected from.
	assert.Contains(t, compose, "QUOTA_ROUTER_CONFIG_FILE: /etc/quota-router/config.yaml",
		"compose.yaml: the controller does not read the canonical configuration")
}

// TestComposeNamesTheRoutingMode requires the deployment to state which
// routing mode it runs in (issue #29). The mode decides whether the controller
// selects a route on its own, so it must be visible in the deployment file
// rather than only in a code default, and the shipped deployment must stay in
// the safe mode.
func TestComposeNamesTheRoutingMode(t *testing.T) {
	document := renderedCompose(t, "compose.yaml")
	controller := serviceOf(t, document, "quota-controller")
	environment := mapOf(controller["environment"])
	mode, ok := environment["QUOTA_ROUTER_ROUTING__MODE"].(string)
	require.True(t, ok, "compose.yaml: quota-controller must set QUOTA_ROUTER_ROUTING__MODE")
	assert.Contains(t, []string{"manual", "shadow", "active"}, mode,
		"compose.yaml: unknown routing mode %q", mode)
	assert.Equal(t, "manual", mode,
		"compose.yaml: the shipped deployment must run in the safe manual mode; the rollout to shadow and active is an operator action")
}

// TestBackupScriptsUseTheVerifiedProcedure guards the operator-level backup
// path (issue #30): the scripts must take the snapshot with the controller's
// own backup command — the one that uses VACUUM INTO and verifies the file —
// and must not fall back to copying the live database while it is written.
func TestBackupScriptsUseTheVerifiedProcedure(t *testing.T) {
	for _, name := range []string{"backup.sh", "restore.sh"} {
		info, err := os.Stat(name)
		require.NoError(t, err, "deploy/%s must exist", name)
		assert.NotZero(t, info.Mode().Perm()&0o111, "deploy/%s must be executable", name)
		raw, err := os.ReadFile(name)
		require.NoError(t, err, "read %s", name)
		body := string(raw)
		assert.Contains(t, body, "quota-controller", "deploy/%s must use the controller binary", name)
		assert.Contains(t, body, "verify-backup", "deploy/%s must verify the backup file", name)
	}
	raw, err := os.ReadFile("backup.sh")
	require.NoError(t, err, "read backup.sh")
	body := string(raw)
	assert.Contains(t, body, "quota-controller backup",
		"backup.sh must take the snapshot with the controller's backup command, not a plain copy")
	assert.NotContains(t, stripComments(body), "cp quota-router.db",
		"backup.sh must not copy the live database file")
	assert.Contains(t, body, "refusing to overwrite",
		"backup.sh must not replace an existing backup")
}

// The backup must be published only after it has been verified: a file that
// failed the check is not a recovery point, and it must not sit under the name
// an operator would restore from. The publication itself must never replace a
// backup that is already there.
func TestBackupScriptPublishesOnlyAVerifiedCopy(t *testing.T) {
	raw, err := os.ReadFile("backup.sh")
	require.NoError(t, err, "read backup.sh")
	body := stripComments(string(raw))

	verify := strings.Index(body, "verify-backup")
	require.NotEqual(t, -1, verify, "backup.sh must verify the copy")
	publish := strings.Index(body, `ln "$part"`)
	require.NotEqual(t, -1, publish, "backup.sh must publish the copy")
	assert.Less(t, verify, publish,
		"backup.sh must verify the copy before it publishes it under the backup name")
	assert.NotContains(t, body, `cat "$part" >"$dest/$name"`,
		"backup.sh must not write the copy straight to the backup name")
	assert.NotContains(t, body, `mv "$part" "$dest/$name"`,
		"backup.sh must not rename the copy into the backup name: a rename replaces an existing backup")
	assert.NotContains(t, body, `cp "$part" "$dest/$name"`,
		"backup.sh must not copy the file straight to the backup name")
	assert.Contains(t, body, "rm -f \"$part\"",
		"backup.sh must remove a copy that failed the verification")
	assert.Contains(t, body, "exit 1",
		"backup.sh must fail when the copy does not verify")
}

// The temporary copy must not outlive the script, and two runs must not share
// its name: a leftover file from a failed run would otherwise be picked up by
// the next one.
func TestBackupScriptCleansUpItsTemporaryCopy(t *testing.T) {
	raw, err := os.ReadFile("backup.sh")
	require.NoError(t, err, "read backup.sh")
	body := stripComments(string(raw))

	assert.Contains(t, body, "trap cleanup EXIT",
		"backup.sh must remove the temporary copy on every path it leaves by")
	assert.Contains(t, body, "keep=0",
		"backup.sh must decide whether the temporary copy is kept")
	assert.Contains(t, body, "keep=1",
		"backup.sh must keep a verified copy it could not publish")
	assert.Contains(t, body, `$$`,
		"backup.sh must give the temporary copy a name no other run uses")
}

// Every path that writes the backup's own name has to come after the
// verification. The test used to check the order for the first publication
// only, so a second path could have published a copy that was never
// verified.
func TestBackupScriptVerifiesBeforeEveryPublicationPath(t *testing.T) {
	raw, err := os.ReadFile("backup.sh")
	require.NoError(t, err, "read backup.sh")
	body := stripComments(string(raw))

	verify := strings.Index(body, "verify-backup")
	require.NotEqual(t, -1, verify, "backup.sh must verify the copy")

	publications := []string{
		`ln "$part" "$dest/$name"`,
		`mv "$part" "$dest/$name"`,
		`cp "$part" "$dest/$name"`,
		`cat "$part" >"$dest/$name"`,
	}
	found := 0
	for _, publication := range publications {
		at := strings.Index(body, publication)
		if at < 0 {
			continue
		}
		found++
		assert.Less(t, verify, at,
			"backup.sh publishes the copy under the backup name before it verifies it: %s", publication)
	}
	require.Greater(t, found, 0, "backup.sh must publish the copy")
}

// The restore must not write over the live database before the copy is known
// to be good: a half-written database is worse than a refused restore.
func TestRestoreScriptStagesAndVerifiesBeforeItReplaces(t *testing.T) {
	raw, err := os.ReadFile("restore.sh")
	require.NoError(t, err, "read restore.sh")
	body := stripComments(string(raw))
	assert.Contains(t, body, "verify-backup",
		"restore.sh must verify the staged copy")
	assert.NotContains(t, body, "cp /backup/restore.db /var/lib/quota-router/quota-router.db",
		"restore.sh must not copy the backup straight over the live database")
	assert.Contains(t, body, "mv -f",
		"restore.sh must replace the live database in one atomic move")
}

// The rename is the commit of the restore: everything that can fail has to
// happen before it, so a failure of the restore cannot leave a database that
// was replaced halfway. The stale sidecars are removed before the rename too:
// a restored database must never inherit the sidecars of the file it
// replaced.
func TestRestoreScriptCommitsWithTheRenameAndNothingFailsAfterIt(t *testing.T) {
	raw, err := os.ReadFile("restore.sh")
	require.NoError(t, err, "read restore.sh")
	body := stripComments(string(raw))
	move := strings.Index(body, "mv -f")
	require.GreaterOrEqual(t, move, 0, "restore.sh must replace the live database in one atomic move")
	sidecars := strings.Index(body, `rm -f "$live-wal"`)
	require.GreaterOrEqual(t, sidecars, 0, "restore.sh must remove the stale sidecars")
	assert.Less(t, sidecars, move,
		"restore.sh removes the stale sidecars after the rename: the restored database can inherit them")
	for _, step := range []string{"chown ", "chmod ", "rm -f", "verify-backup"} {
		assert.NotContains(t, body[move:], step,
			"restore.sh does %q after the rename: the restore is committed by the rename, nothing may fail after it", step)
	}
}

// The cleanup of the temporary copy is behaviour, not text: the test runs the
// script with a stand-in for docker and looks at what is left on disk. A
// script that keeps the fragments but does not remove the file fails here.
func TestBackupScriptRemovesItsTemporaryCopyWhenItPublishes(t *testing.T) {
	stub := newBackupStubs(t)
	dest := filepath.Join(t.TempDir(), "backups")
	sentinel := operatorFile(t, dest)

	code, out, part := stub.run(t, dest, nil)

	require.Equal(t, 0, code, "backup.sh failed: %s", out)
	require.NotEmpty(t, part, "backup.sh did not copy the backup to a temporary name")
	assert.True(t, strings.HasSuffix(part, ".part"),
		"the temporary copy does not carry a temporary name: %s", part)
	assert.NoFileExists(t, part, "backup.sh left its temporary copy behind")
	assert.NotEmpty(t, stub.published(t, dest), "backup.sh published no backup")
	assert.FileExists(t, sentinel, "the cleanup removed a file of the operator's")
}

// A copy that failed the verification is not a recovery point: it must not
// survive under any name.
func TestBackupScriptRemovesItsTemporaryCopyWhenTheVerificationFails(t *testing.T) {
	stub := newBackupStubs(t)
	dest := filepath.Join(t.TempDir(), "backups")
	sentinel := operatorFile(t, dest)

	code, out, part := stub.run(t, dest, []string{"STUB_VERIFY_RC=1"})

	assert.Equal(t, 1, code, "backup.sh published a copy that did not verify: %s", out)
	assert.NoFileExists(t, part, "backup.sh kept a copy that did not verify")
	assert.Empty(t, stub.published(t, dest), "backup.sh published a copy that did not verify")
	assert.FileExists(t, sentinel, "the cleanup removed a file of the operator's")
}

// operatorFile puts a file of the operator's own into the destination
// directory and reports its name: the cleanup of the temporary copy must
// leave it alone.
func operatorFile(t *testing.T, dest string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dest, 0o700))
	path := filepath.Join(dest, "operator-file")
	require.NoError(t, os.WriteFile(path, []byte("the operator's own file\n"), 0o600))
	return path
}

// A copy that could not be published is kept: the operator moves it into
// place by hand. It must not be silently dropped.
func TestBackupScriptKeepsTheVerifiedCopyItCouldNotPublish(t *testing.T) {
	stub := newBackupStubs(t)
	stub.failingLink(t)
	dest := filepath.Join(t.TempDir(), "backups")

	code, out, part := stub.run(t, dest, nil)

	assert.Equal(t, 1, code, "backup.sh reported success without publishing: %s", out)
	assert.Contains(t, out, "could not be published",
		"backup.sh did not tell the operator that the backup was not published")
	assert.FileExists(t, part, "backup.sh dropped the verified copy it could not publish")
	assert.Empty(t, stub.published(t, dest), "backup.sh published a backup without a hard link")
}

// Two runs must not share the name of their temporary copy: the second one
// would otherwise work on the file of the first.
func TestBackupScriptGivesEveryRunItsOwnTemporaryCopy(t *testing.T) {
	stub := newBackupStubs(t)
	// Neither run publishes, so neither takes the backup's own name and both
	// go on to their temporary copy.
	stub.failingLink(t)
	dest := filepath.Join(t.TempDir(), "backups")
	barrier := filepath.Join(stub.dir, "barrier")

	first, firstPID := stub.start(t, dest, []string{"STUB_BARRIER=" + barrier})
	second, secondPID := stub.start(t, dest, []string{"STUB_BARRIER=" + barrier})
	firstCode := exitCode(t, first.Wait())
	secondCode := exitCode(t, second.Wait())

	// The exit code is the one of a run that could not publish its backup.
	// A run that waited at the barrier alone would leave with its own code,
	// so this also says that the two runs really overlapped.
	require.NotEqual(t, 42, firstCode, "the first run waited at the barrier alone")
	require.NotEqual(t, 42, secondCode, "the second run waited at the barrier alone")
	assert.Equal(t, 1, firstCode, "the first run did not fail as it should have")
	assert.Equal(t, 1, secondCode, "the second run did not fail as it should have")

	arrivals, err := os.ReadDir(barrier)
	require.NoError(t, err, "the runs did not reach the barrier")
	assert.Len(t, arrivals, 2,
		"the two runs did not copy the backup at the same time")

	firstPart := stub.partOf(t, firstPID)
	secondPart := stub.partOf(t, secondPID)
	require.NotEmpty(t, firstPart, "the first run did not copy the backup to a temporary name")
	require.NotEmpty(t, secondPart, "the second run did not copy the backup to a temporary name")
	assert.NotEqual(t, firstPart, secondPart, "two runs shared the name of their temporary copy")
	assert.Len(t, stub.kept(t, dest), 2, "the runs did not leave a temporary copy each")
}

// exitCode is the code a finished process left with.
func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exit, ok := err.(*exec.ExitError)
	require.True(t, ok, "the process did not finish with an exit code: %v", err)
	return exit.ExitCode()
}

// The two copies of a backup are the snapshot in the volume and the copy on
// the host. The snapshot must not be removed before the copy has been
// verified: a run that fails in between would leave no copy of the backup at
// all.
func TestBackupScriptKeepsTheSnapshotUntilTheCopyIsPublished(t *testing.T) {
	stub := newBackupStubs(t)
	dest := filepath.Join(t.TempDir(), "backups")

	code, out, _ := stub.run(t, dest, nil)

	require.Equal(t, 0, code, "backup.sh failed: %s", out)
	assert.Empty(t, stub.snapshots(t), "the published backup left its snapshot in the volume")
}

// A copy that failed the verification must not take the snapshot with it: the
// snapshot in the volume is then the only copy the operator has left.
func TestBackupScriptKeepsTheSnapshotWhenTheVerificationFails(t *testing.T) {
	stub := newBackupStubs(t)
	dest := filepath.Join(t.TempDir(), "backups")

	code, out, _ := stub.run(t, dest, []string{"STUB_VERIFY_RC=1"})

	assert.Equal(t, 1, code, "backup.sh published a copy that did not verify: %s", out)
	assert.Len(t, stub.snapshots(t), 1,
		"the failed verification took the snapshot with it: the backup has no copy left")
}

// backupStubs is a directory with a stand-in for docker in it, so the backup
// script can be run without a container.
type backupStubs struct {
	dir  string
	log  string
	runs int
}

func newBackupStubs(t *testing.T) *backupStubs {
	t.Helper()
	dir := t.TempDir()
	stub := &backupStubs{
		dir: dir,
		log: filepath.Join(dir, "cp.log"),
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "volume"), 0o700))
	script := `#!/bin/sh
# A stand-in for docker: the controller is running, the copy lands where the
# script asks for it, and the verification is decided by the test.
case "$2" in
ps)
	echo quota-controller
	exit 0
	;;
cp)
	for last do :; done
	printf 'backup bytes\n' >"$last"
	printf '%s\n' "$last" >>"$STUB_LOG"
	# The barrier holds the copy until the other run has arrived, so two
	# runs really do overlap. Every run leaves a marker of its own, so the
	# wait does not depend on how two writes to one file interleave. The
	# deadline is a wall-clock one: a loaded machine delays the processes,
	# and the wait must survive that. A run that waits alone gives up with
	# its own exit code: it did not overlap with anything.
	if [ -n "${STUB_BARRIER:-}" ]; then
		mkdir -p "$STUB_BARRIER"
		printf 'arrived\n' >"$STUB_BARRIER/$$"
		deadline=$(( $(date +%s) + ${STUB_BARRIER_TIMEOUT:-60} ))
		while [ "$(ls -1 "$STUB_BARRIER" | wc -l)" -lt 2 ]; do
			if [ "$(date +%s)" -ge "$deadline" ]; then
				exit 42
			fi
			sleep 0.1 2>/dev/null || sleep 1
		done
	fi
	exit 0
	;;
run)
	exit "${STUB_VERIFY_RC:-0}"
	;;
exec)
	# The snapshot is taken in the volume and removed from it again. The
	# stand-in keeps the state of the volume, so the test can see whether the
	# snapshot was removed before the copy had been verified.
	verb=""
	for arg in "$@"; do
		case "$arg" in
		backup|rm) verb="$arg" ;;
		esac
	done
	path=""
	for arg in "$@"; do
		path="$arg"
	done
	case "$verb" in
	backup)
		printf 'snapshot bytes\n' >"$STUB_VOLUME/$(basename "$path")"
		;;
	rm)
		rm -f "$STUB_VOLUME/$(basename "$path")"
		;;
	esac
	exit 0
	;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	return stub
}

// snapshots lists the files the stand-in's volume holds: the snapshots that
// were taken and not removed again.
func (b *backupStubs) snapshots(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(b.dir, "volume"))
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// failingLink replaces the hard link with a command that fails, the way a
// filesystem without hard links behaves.
func (b *backupStubs) failingLink(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(b.dir, "ln"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
}

func (b *backupStubs) env(extra []string) []string {
	// The path holds the stand-ins and the ordinary system commands, and
	// nothing else: the test must run the script, not the tooling of the
	// machine it runs on.
	env := append([]string{}, os.Environ()...)
	env = append(env,
		"PATH="+b.dir+":/usr/bin:/bin:/usr/local/bin",
		"STUB_LOG="+b.log,
		"STUB_VOLUME="+filepath.Join(b.dir, "volume"),
	)
	return append(env, extra...)
}

// run executes the backup script and reports its exit code, its output and the
// name of the temporary copy it used.
func (b *backupStubs) run(t *testing.T, dest string, extra []string) (int, string, string) {
	t.Helper()
	cmd, _ := b.command(t, dest, extra)
	out, err := cmd.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return code, string(out), b.lastPart(t)
}

// start runs the backup script in the background, for the test that needs two
// runs at the same time. It reports the file the run recorded its process id
// in.
func (b *backupStubs) start(t *testing.T, dest string, extra []string) (*exec.Cmd, string) {
	t.Helper()
	cmd, pidLog := b.command(t, dest, extra)
	require.NoError(t, cmd.Start())
	return cmd, pidLog
}

func (b *backupStubs) command(t *testing.T, dest string, extra []string) (*exec.Cmd, string) {
	t.Helper()
	// The script records its own process id before it starts, so the test can
	// tell whether the temporary copy carries it.
	b.runs++
	pidLog := filepath.Join(b.dir, fmt.Sprintf("pid-%d.log", b.runs))
	cmd := exec.Command("sh", "-c", `printf '%s\n' "$$" >"$STUB_PIDLOG"; exec ./backup.sh "$1"`, "backup.sh", dest)
	cmd.Env = append(b.env(extra), "STUB_PIDLOG="+pidLog)
	return cmd, pidLog
}

// lastPart is the temporary copy of the last run that got that far.
func (b *backupStubs) lastPart(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(b.log)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// partOf is the temporary copy of the run that recorded the process id in the
// given file.
func (b *backupStubs) partOf(t *testing.T, pidLog string) string {
	t.Helper()
	raw, err := os.ReadFile(b.log)
	if err != nil {
		return ""
	}
	pid, err := os.ReadFile(pidLog)
	require.NoError(t, err, "the run did not record its process id")
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.Contains(line, strings.TrimSpace(string(pid))) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// published lists the backups that carry the backup's own name.
func (b *backupStubs) published(t *testing.T, dest string) []string {
	t.Helper()
	var names []string
	for _, name := range b.kept(t, dest) {
		if strings.HasPrefix(name, "quota-router-") {
			names = append(names, name)
		}
	}
	return names
}

// kept lists the files the destination directory holds.
func (b *backupStubs) kept(t *testing.T, dest string) []string {
	t.Helper()
	entries, err := os.ReadDir(dest)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// stripComments drops inline comments so a comment that mentions a value cannot
// satisfy an assertion the real value fails, e.g. `mem_limit: 64m  # was 128m`.
func stripComments(doc string) string {
	lines := strings.Split(doc, "\n")
	for i, line := range lines {
		if j := strings.Index(line, " #"); j >= 0 {
			lines[i] = strings.TrimRight(line[:j], " ")
		}
	}
	return strings.Join(lines, "\n")
}

// TestEnvExampleCoversTheDeployment requires the secrets file to declare every
// credential the deployment reads, and to name only canonical ones: the name
// the operator writes is the name the deployment maps to the names the
// containers read (issue #269).
func TestEnvExampleCoversTheDeployment(t *testing.T) {
	env, err := os.ReadFile(".env.example")
	require.NoError(t, err, "read .env.example")
	declared := map[string]bool{}
	for _, line := range strings.Split(string(env), "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(name, "#") {
			declared[name] = true
		}
	}
	for _, name := range []string{
		"QUOTA_ROUTER_AUTH__TOKEN",
		"BIFROST_VIRTUAL_KEY",
		"MINIMAX_API_KEY",
		"COMMANDCODE_API_KEY",
		"MINIMAX_API_KEY_B",
		"COMMANDCODE_API_KEY_B",
	} {
		assert.True(t, declared[name], ".env.example does not declare %q, which the deployment reads", name)
	}
	// The variables of the removed proxy are gone: a name the deployment does
	// not read is a secret an operator maintains for nothing.
	for _, name := range []string{
		"LITELLM_MASTER_KEY",
		"MINIMAX_TOKEN_PLAN_KEY",
		"COMMAND_CODE_API_KEY",
		"QUOTA_ROUTER_PROXY_ORIGIN",
		"MINIMAX_API_KEY_A",
		"COMMANDCODE_API_KEY_A",
	} {
		assert.False(t, declared[name], ".env.example still declares %q, which the deployment does not read", name)
	}
}

// TestDockerignoreExcludesSecrets guards the controller's build context: the
// Dockerfile runs COPY . . from the repository root, so an unignored .env or
// config.yaml would reach the builder and its layer cache.
func TestDockerignoreExcludesSecrets(t *testing.T) {
	raw, err := os.ReadFile("../.dockerignore")
	require.NoError(t, err, "read ../.dockerignore")
	var patterns []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			patterns = append(patterns, line)
		}
	}

	// Docker matches a pattern from any path segment, so ".env" covers both
	// the root file and deploy/.env; "deploy/.env" alone would not.
	for _, want := range []string{".env", "config.yaml", "*.db"} {
		assert.Contains(t, patterns, want,
			".dockerignore does not exclude %q; the controller's build context would carry it", want)
	}
}
