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
	"go.yaml.in/yaml/v3"
)

// TestComposeContract guards the #6 acceptance criteria that would otherwise
// regress silently. It reads the file as text: the repository has no YAML
// dependency and this is not worth adding one for.
func TestComposeContract(t *testing.T) {
	raw, err := os.ReadFile("compose.yaml")
	require.NoError(t, err, "read compose.yaml")
	doc := string(raw)
	services, ok := serviceBlocks(stripComments(doc))
	require.True(t, ok, "compose.yaml: no top-level services: mapping")

	for _, name := range []string{"quota-controller", "litellm"} {
		assert.Contains(t, services, name, "compose.yaml: service %q missing", name)
	}
	// Values are asserted, not just field presence: issue #6 names 128 MiB for
	// the controller, so a silent raise or drop must fail the build.
	for _, c := range []struct {
		what   string
		block  string
		needle string
	}{
		{"controller restart policy", services["quota-controller"], "restart: unless-stopped"},
		{"controller 128m memory limit", services["quota-controller"], "mem_limit: 128m"},
		{"controller cpu limit", services["quota-controller"], "cpus:"},
		{"controller health probes /health", services["quota-controller"], "127.0.0.1:8080/health"},
		{"litellm restart policy", services["litellm"], "restart: unless-stopped"},
		{"litellm memory limit", services["litellm"], "mem_limit:"},
		{"litellm cpu limit", services["litellm"], "cpus:"},
		{"litellm health probes liveliness", services["litellm"], "127.0.0.1:4000/health/liveliness"},
	} {
		assert.Contains(t, c.block, c.needle, "compose.yaml: missing %s", c.what)
	}

	// Issue #6 forbids one edge specifically: LiteLLM must not wait on the
	// controller. Other edges (a future database) stay legal.
	dep := dependsOn(services["litellm"])
	assert.NotContains(t, dep, "quota-controller", "compose.yaml: litellm depends_on %q; it must start with the controller down", dep)
	assert.NotContains(t, stripComments(doc), ":latest", "compose.yaml: floating image tag (:latest or :stable)")
	assert.NotContains(t, stripComments(doc), ":stable", "compose.yaml: floating image tag (:latest or :stable)")
	// A complete digest, not just the "sha256:" prefix: a truncated digest is
	// an invalid reference that would only fail at run time.
	digest := regexp.MustCompile(`litellm:v1\.110\.0@sha256:[0-9a-f]{64}\b`)
	assert.True(t, digest.MatchString(services["litellm"]),
		"compose.yaml: litellm image is not pinned by a full v1.110.0 tag@sha256:<64 hex> digest")
	got := publishedPorts(services["litellm"])
	require.Len(t, got, 1, "compose.yaml: litellm must publish exactly one host port")
	assert.Equal(t, "127.0.0.1:4000:4000", got[0], "compose.yaml: litellm must publish exactly 127.0.0.1:4000:4000")
	// The controller publishes the routing API for an agent on the host
	// (issue #76), and only on loopback: the API answers route decisions and
	// takes usage reports. A published "8080:8080" would expose both to the
	// network, so the mapping must name the loopback address.
	got = publishedPorts(services["quota-controller"])
	require.Len(t, got, 1, "compose.yaml: quota-controller must publish exactly one host port")
	assert.Equal(t, "127.0.0.1:8080:8080", got[0], "compose.yaml: quota-controller must publish 127.0.0.1:8080:8080")
	// No service may publish a port on every host interface.
	for _, name := range []string{"quota-controller", "litellm"} {
		for _, p := range publishedPorts(services[name]) {
			assert.Contains(t, p, "127.0.0.1:",
				"compose.yaml: %s publishes %q on every host interface", name, p)
		}
	}
}

// TestComposeNamesTheRoutingMode requires the deployment to state which
// routing mode it runs in (issue #29). The mode decides whether the controller
// selects a route on its own, so it must be visible in the deployment file
// rather than only in a code default, and the shipped deployment must stay in
// the safe mode.
func TestComposeNamesTheRoutingMode(t *testing.T) {
	raw, err := os.ReadFile("compose.yaml")
	require.NoError(t, err, "read compose.yaml")
	services, ok := serviceBlocks(stripComments(string(raw)))
	require.True(t, ok, "compose.yaml: no top-level services: mapping")

	pattern := regexp.MustCompile(`QUOTA_ROUTER_ROUTING__MODE:\s*(\w+)`)
	match := pattern.FindStringSubmatch(services["quota-controller"])
	require.Len(t, match, 2, "compose.yaml: quota-controller must set QUOTA_ROUTER_ROUTING__MODE")
	assert.Contains(t, []string{"manual", "shadow", "active"}, match[1],
		"compose.yaml: unknown routing mode %q", match[1])
	assert.Equal(t, "manual", match[1],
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

// serviceBlocks returns one block per service name declared under the
// top-level services: mapping. Names outside that mapping are ignored.
func serviceBlocks(doc string) (map[string]string, bool) {
	blocks := map[string]string{}
	inServices, sawServices := false, false
	name := ""
	var body []string
	flush := func() {
		if name != "" {
			blocks[name] = strings.Join(body, "\n")
		}
	}
	for _, line := range strings.Split(doc, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			// A new top-level key ends the services mapping.
			flush()
			name, body = "", nil
			inServices = line == "services:"
			sawServices = sawServices || inServices
			continue
		}
		if !inServices {
			continue
		}
		// A service key is indented exactly two spaces and ends with a colon.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") &&
			strings.HasSuffix(line, ":") {
			flush()
			name = strings.TrimSuffix(strings.TrimSpace(line), ":")
			body = nil
			continue
		}
		if name != "" {
			body = append(body, line)
		}
	}
	flush()
	return blocks, sawServices
}

// dependsOn returns the services the block depends on, space-joined, or "".
// Both Compose syntaxes are read: `depends_on: [a, b]` and the block list
// under a bare `depends_on:`.
func dependsOn(block string) string {
	var names []string
	in := false
	for _, line := range strings.Split(block, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "depends_on:") {
			inline := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "depends_on:")), "[]")
			names = append(names, strings.Split(inline, ",")...)
			in = inline == ""
			continue
		}
		if !in {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "- "):
			names = append(names, strings.TrimPrefix(trimmed, "- "))
		case strings.HasSuffix(trimmed, ":") && strings.HasPrefix(line, "      "):
			// Long syntax: depends_on: {service: {condition: ...}}
			names = append(names, strings.TrimSuffix(trimmed, ":"))
		default:
			return strings.Join(strings.Fields(strings.Join(names, " ")), " ")
		}
	}
	return strings.Join(strings.Fields(strings.Join(names, " ")), " ")
}

// publishedPorts returns the port mappings of a block, in file order.
func publishedPorts(block string) []string {
	var ports []string
	in := false
	for _, line := range strings.Split(block, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "ports:" {
			in = true
			continue
		}
		if !in {
			continue
		}
		if !strings.HasPrefix(trimmed, "- ") {
			break
		}
		ports = append(ports, strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")), `"'`))
	}
	return ports
}

// TestLiteLLMConfigContract guards the provider wiring verified in issue #8.
// Each assertion encodes a failure measured against the pinned image, so a
// regression fails here instead of surfacing as a confusing runtime error.
func TestLiteLLMConfigContract(t *testing.T) {
	cfg := readLiteLLMConfig(t)

	// The full tuple per model, decoded rather than matched as text: quoting a
	// value is legal YAML and must not fail the build, while a changed upstream
	// provider, base URL or credential name must.
	want := map[string]struct{ model, apiBase, apiKey string }{
		"minimax/MiniMax-M2.7": {
			model:   "openai/MiniMax-M2.7",
			apiBase: "https://api.minimax.io/v1",
			apiKey:  "os.environ/MINIMAX_TOKEN_PLAN_KEY",
		},
		// The routing alias of that model: the agent calls the proxy with the
		// alias, so the proxy serves it under that name as well. The alias
		// entries are added below, derived from the catalogue.
		"commandcode/recursive/flint-v1.0:free": {
			model:   "openai/recursive/flint-v1.0:free",
			apiBase: "https://api.commandcode.ai/provider/v1",
			apiKey:  "os.environ/COMMAND_CODE_API_KEY",
		},
		"commandcode/stealth/glyph-cluster:free": {
			model:   "openai/stealth/glyph-cluster:free",
			apiBase: "https://api.commandcode.ai/provider/v1",
			apiKey:  "os.environ/COMMAND_CODE_API_KEY",
		},
		"commandcode/deepseek-v4.1-flash": {
			model: "anthropic/deepseek/deepseek-v4.1-flash",
			// LiteLLM appends /v1/messages to an anthropic api_base, so a trailing
			// /v1 produces .../v1/v1/messages and a 404. Verified on the image.
			apiBase: "https://api.commandcode.ai/provider",
			apiKey:  "os.environ/COMMAND_CODE_API_KEY",
		},
	}
	// The routing aliases of the catalogue are entries of their own: the same
	// upstream model under the name the agent calls with. Their names come
	// from the catalogue, so the alias list is written down once.
	for _, alias := range catalogueAliases(t) {
		if !alias.enabled {
			continue
		}
		base, ok := want[alias.model]
		if !ok {
			assert.Fail(t, "unknown catalogue model",
				"config.example.yaml: alias %q names %q, which this contract does not pin", alias.name, alias.model)
			continue
		}
		want[alias.name] = base
	}
	assert.Equal(t, len(want), len(cfg.models), "litellm-config.yaml: models configured")
	// A duplicate would otherwise pay for a missing model in the count check.
	seen := map[string]int{}
	for _, m := range cfg.models {
		seen[m.name]++
	}
	for name, n := range seen {
		assert.Equal(t, 1, n, "litellm-config.yaml: model %q is configured %d times", name, n)
	}
	for _, m := range cfg.models {
		exp, ok := want[m.name]
		if !ok {
			assert.Fail(t, "unexpected model", "litellm-config.yaml: unexpected model %q", m.name)
			continue
		}
		assert.Equal(t, exp.model, m.model, "litellm-config.yaml: %s model", m.name)
		assert.Equal(t, exp.apiBase, m.apiBase, "litellm-config.yaml: %s api_base", m.name)
		assert.Equal(t, exp.apiKey, m.apiKey, "litellm-config.yaml: %s api_key (never a literal)", m.name)
		// An anthropic provider with no api_base would fall through to the vendor's
		// default host, which is not this account's provider.
		if strings.HasPrefix(m.model, "anthropic/") {
			assert.NotEmpty(t, m.apiBase, "litellm-config.yaml: %s needs an explicit api_base", m.name)
		}
	}

	// Inference and quota are different hosts. A quota host used as api_base
	// would make every model request a quota lookup.
	for _, m := range cfg.models {
		assert.NotContains(t, m.apiBase, "www.minimax.io",
			"litellm-config.yaml: %s api_base uses the quota host, not the inference host", m.name)
	}
	// Verified: without disable_cooldowns, one rejected provider key marks the
	// deployment unhealthy and the next request answers 429, which reads as rate
	// limiting; num_retries must stay 0 so a retry cannot repeat a tool call.
	assert.True(t, cfg.router.DisableCooldowns, "litellm-config.yaml: router_settings.disable_cooldowns must be true")
	assert.Equal(t, 0, cfg.router.NumRetries, "litellm-config.yaml: router_settings.num_retries")
}

// liteLLMConfig is the slice of the proxy config these tests assert on.
type liteLLMConfig struct {
	raw    string
	models []liteLLMModel
	router struct {
		DisableCooldowns bool `yaml:"disable_cooldowns"`
		NumRetries       int  `yaml:"num_retries"`
	}
	settings struct {
		Callbacks []string `yaml:"callbacks"`
	}
}

type liteLLMModel struct {
	name    string
	model   string
	apiBase string
	apiKey  string
}

// readLiteLLMConfig decodes litellm-config.yaml with the YAML parser the project
// already depends on through koanf, so a quoted or reflowed value is judged by
// meaning rather than by spelling.
func readLiteLLMConfig(t *testing.T) liteLLMConfig {
	t.Helper()
	raw, err := os.ReadFile("litellm-config.yaml")
	require.NoError(t, err, "read litellm-config.yaml")
	var doc struct {
		ModelList []struct {
			ModelName  string `yaml:"model_name"`
			Parameters struct {
				Model   string `yaml:"model"`
				APIBase string `yaml:"api_base"`
				APIKey  string `yaml:"api_key"`
			} `yaml:"litellm_params"`
		} `yaml:"model_list"`
		Router struct {
			DisableCooldowns bool `yaml:"disable_cooldowns"`
			NumRetries       int  `yaml:"num_retries"`
		} `yaml:"router_settings"`
		Settings struct {
			Callbacks []string `yaml:"callbacks"`
		} `yaml:"litellm_settings"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc), "parse litellm-config.yaml")
	cfg := liteLLMConfig{raw: string(raw), router: doc.Router}
	cfg.settings.Callbacks = doc.Settings.Callbacks
	for _, m := range doc.ModelList {
		cfg.models = append(cfg.models, liteLLMModel{
			name: m.ModelName, model: m.Parameters.Model,
			apiBase: m.Parameters.APIBase, apiKey: m.Parameters.APIKey,
		})
	}
	return cfg
}

// TestUsageCallbackWiring guards the wiring of the usage callback shim
// (issue #69). The proxy loads the shim from the file next to its config, so
// three things have to hold together: the file is mounted under the name the
// config names it by, the config names the instance, and both services hold
// the token the reports are sent with.
func TestUsageCallbackWiring(t *testing.T) {
	const callback = "custom_callbacks.quota_router_usage"

	compose, err := os.ReadFile("compose.yaml")
	require.NoError(t, err, "read compose.yaml")
	assert.Contains(t, string(compose), "./custom_callbacks.py:/app/custom_callbacks.py:ro",
		"compose.yaml: the shim is not mounted next to the proxy's config")
	// The controller refuses every report without a token, so the proxy has
	// to hold the same one the controller holds.
	assert.Contains(t, string(compose), "QUOTA_ROUTER_AUTH__TOKEN",
		"compose.yaml: the proxy has no controller token, so the shim's reports are refused")

	cfg := readLiteLLMConfig(t)
	assert.Equal(t, []string{callback}, cfg.settings.Callbacks,
		"litellm-config.yaml: litellm_settings.callbacks")

	// The smoke deployment runs the same shim, so its config names it too.
	e2e, err := os.ReadFile("e2e/litellm-config.yaml")
	require.NoError(t, err, "read e2e/litellm-config.yaml")
	assert.Contains(t, string(e2e), callback,
		"e2e/litellm-config.yaml: the smoke deployment does not load the shim")

	env, err := os.ReadFile(".env.example")
	require.NoError(t, err, "read .env.example")
	assert.Contains(t, string(env), "QUOTA_ROUTER_AUTH__TOKEN=",
		".env.example does not declare the controller token the shim reports with")
}

// TestClientHeadersAreNotForwardedUpstream guards the one hop that could leak a
// credential: the proxy's own header X-Quota-Router-Self-Reported carries the
// deployment's secret (docs/request-usage.md). LiteLLM forwards client headers
// to the provider when forward_client_headers_to_llm_api is on, so the setting
// has to stay off in every config the deployment ships.
func TestClientHeadersAreNotForwardedUpstream(t *testing.T) {
	for _, path := range []string{"litellm-config.yaml", "e2e/litellm-config.yaml"} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err, "read %s", path)
		var doc struct {
			General map[string]any `yaml:"general_settings"`
			LLM     map[string]any `yaml:"litellm_settings"`
		}
		require.NoError(t, yaml.Unmarshal(raw, &doc), "parse %s", path)
		for name, section := range map[string]map[string]any{
			"general_settings": doc.General,
			"litellm_settings": doc.LLM,
		} {
			value, ok := section["forward_client_headers_to_llm_api"]
			if !ok {
				continue
			}
			assert.NotEqual(t, true, value,
				"%s: %s.forward_client_headers_to_llm_api forwards the client's headers - and the self-reported secret - to the provider", path, name)
		}
	}
}

// TestEnvExampleCoversConfig reads the variables litellm-config.yaml injects and
// requires each to be declared in .env.example, so setup cannot miss one.
func TestEnvExampleCoversConfig(t *testing.T) {
	cfg, err := os.ReadFile("litellm-config.yaml")
	require.NoError(t, err, "read litellm-config.yaml")
	env, err := os.ReadFile(".env.example")
	require.NoError(t, err, "read .env.example")
	declared := map[string]bool{}
	for _, line := range strings.Split(string(env), "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(name, "#") {
			declared[name] = true
		}
	}
	for _, line := range strings.Split(string(cfg), "\n") {
		name, ok := strings.CutPrefix(strings.TrimSpace(line), "api_key: os.environ/")
		if !ok {
			continue
		}
		assert.True(t, declared[name], ".env.example does not declare %q, which litellm-config.yaml requires", name)
	}
}

// catalogueAlias is one entry of the shipped catalogue's model_aliases.
type catalogueAlias struct {
	// name is the routing alias the controller returns.
	name string
	// model is the LiteLLM model id the alias names.
	model string
	// enabled reports whether the alias is in routing. A disabled alias is
	// configured but never selected, so the proxy need not serve it.
	enabled bool
}

// catalogueAliases reads the aliases of the shipped example catalogue. The
// alias list lives in that file and nowhere else, so the tests that need it
// read it from there instead of writing it down a second time.
func catalogueAliases(t *testing.T) []catalogueAlias {
	t.Helper()
	raw, err := os.ReadFile("../config.example.yaml")
	require.NoError(t, err, "read ../config.example.yaml")
	var doc struct {
		LiteLLM struct {
			// Both catalogue forms are legal: `fast: minimax/MiniMax-M2.7` and
			// `fast: {model: minimax/MiniMax-M2.7}`.
			ModelAliases map[string]any `yaml:"model_aliases"`
		} `yaml:"litellm"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc), "parse ../config.example.yaml")
	require.NotEmpty(t, doc.LiteLLM.ModelAliases, "config.example.yaml: no model_aliases to check")
	var out []catalogueAlias
	for name, entry := range doc.LiteLLM.ModelAliases {
		alias := catalogueAlias{name: name, enabled: true}
		if model, ok := entry.(string); ok {
			alias.model = model
		} else {
			full, _ := entry.(map[string]any)
			alias.model, _ = full["model"].(string)
			if off, present := full["enabled"].(bool); present {
				alias.enabled = off
			}
		}
		out = append(out, alias)
	}
	return out
}

// TestSmokeRunKeepsTheProductionImageTag guards the image tags of the
// production deployment. The smoke run builds the controller image itself, and
// writing it under the tag the production deployment uses would change what
// the next production deployment starts: the running container keeps its
// image, but the tag behind it would no longer be the one that was deployed.
func TestSmokeRunKeepsTheProductionImageTag(t *testing.T) {
	const productionTag = "quota-controller:local"

	raw, err := os.ReadFile("compose.yaml")
	require.NoError(t, err, "read compose.yaml")
	assert.Contains(t, string(raw), productionTag,
		"compose.yaml: the production image tag changed; this test has to follow it")

	for _, file := range []string{"e2e/Dockerfile.controller", "e2e/run-e2e.sh"} {
		body, err := os.ReadFile(file)
		require.NoError(t, err, "read %s", file)
		for _, line := range strings.Split(string(body), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue // a comment may name the tag to explain the difference
			}
			if !strings.Contains(trimmed, productionTag) {
				continue
			}
			// Only the lines that build or base an image matter; a file may
			// mention the tag to say why it does not use it.
			if file == "e2e/Dockerfile.controller" && !strings.HasPrefix(trimmed, "FROM") {
				continue
			}
			if file == "e2e/run-e2e.sh" && !strings.Contains(trimmed, "docker build") {
				continue
			}
			assert.Fail(t, "the production image tag is used",
				"%s builds under the production image tag %q; the smoke run must use a tag of its own", file, productionTag)
		}
	}

	// The override file names the tag the smoke deployment is built under, and
	// "compose build" writes it: a tag of the production deployment's there
	// would put the smoke image behind the production tag.
	override, err := os.ReadFile("e2e/compose.e2e.yaml")
	require.NoError(t, err, "read e2e/compose.e2e.yaml")
	for _, line := range strings.Split(string(override), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // a comment may name the tag to explain the difference
		}
		if !strings.HasPrefix(trimmed, "image:") {
			continue
		}
		tag := strings.TrimSpace(strings.TrimPrefix(trimmed, "image:"))
		assert.NotEqual(t, productionTag, tag,
			"e2e/compose.e2e.yaml builds the smoke image under the production image tag %q; the smoke run must use a tag of its own", productionTag)
	}
}

// TestCatalogueMatchesLiteLLMConfig is the offline half of issue #15's "validate
// aliases against the LiteLLM configuration": the shipped example catalogue and
// the proxy config are two files that must name the same models, and nothing else
// ever compares them. The runtime half is cfg.VerifyCatalogue in internal/config.
func TestCatalogueMatchesLiteLLMConfig(t *testing.T) {
	// A name configured twice is ambiguous: which entry the proxy serves is then
	// an accident of file order, so a duplicate fails here even when one of the
	// entries happens to be the right one.
	served := map[string]liteLLMModel{}
	for _, m := range readLiteLLMConfig(t).models {
		// An entry with no model_name is not a name the proxy can serve, and an
		// empty string would otherwise pass for one key.
		assert.NotEmpty(t, m.name, "litellm-config.yaml: a model_list entry has no model_name")
		_, dup := served[m.name]
		assert.False(t, dup,
			"litellm-config.yaml: model %q is configured more than once, so the entry the proxy serves is ambiguous", m.name)
		served[m.name] = m
	}

	for _, alias := range catalogueAliases(t) {
		_, ok := served[alias.model]
		assert.True(t, ok,
			"config.example.yaml: alias %q names %q, which litellm-config.yaml does not serve", alias.name, alias.model)
		// The agent calls the proxy with the alias the controller returned, and
		// LiteLLM resolves a request by model_name alone. A proxy that serves
		// only the model id answers 400 "Invalid model name" to the alias. A
		// disabled alias is out of routing, so the controller never selects it
		// and the proxy need not serve it.
		if !alias.enabled {
			continue
		}
		aliasEntry, ok := served[alias.name]
		assert.True(t, ok,
			"config.example.yaml: alias %q is not served by litellm-config.yaml; the agent calls the proxy with the alias", alias.name)
		if !ok {
			continue
		}
		// The alias is one model under a second name, so it must name the same
		// upstream model, base URL and credential as the entry the catalogue
		// points at. Otherwise the agent would talk to another model than the
		// catalogue names, at another price and with other capabilities.
		modelEntry, ok := served[alias.model]
		if !ok {
			continue
		}
		assert.Equal(t, modelEntry.model, aliasEntry.model,
			"config.example.yaml: alias %q names a different upstream model than %q", alias.name, alias.model)
		assert.Equal(t, modelEntry.apiBase, aliasEntry.apiBase,
			"config.example.yaml: alias %q names a different api_base than %q", alias.name, alias.model)
		assert.Equal(t, modelEntry.apiKey, aliasEntry.apiKey,
			"config.example.yaml: alias %q names a different api_key than %q", alias.name, alias.model)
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
