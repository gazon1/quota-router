package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The presence of the spool of the gateway in an archive is a fact of its
// own: a deployment with a gateway whose spool is empty and a deployment
// without a gateway look the same in the files of an archive, and a restore
// that cannot tell them apart either refuses a restore it should publish or
// publishes a spool into a deployment that has no gateway. The tests below
// are about that presence: how it is written down, how it is read back and
// what the procedure does with it.

// manifestOfArchive reads the manifest of an archive.
func manifestOfArchive(t *testing.T, archive string) string {
	t.Helper()
	out, err := exec.Command("tar", "-xzOf", archive, "manifest.json").Output()
	require.NoError(t, err, "read the manifest of %s", archive)
	return string(out)
}

// An archive of a deployment with a gateway says that it has a spool, even
// when the spool holds no record at all: the presence of the spool is not
// the emptiness of the spool.
func TestABackupOfADeploymentWithAGatewaySaysThatItHasASpool(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, nil)
	require.Equal(t, 0, code, "the backup failed: %s", out)

	archives := publishedArchives(t, dest)
	require.Len(t, archives, 1, "the backup published no archive")
	manifest := manifestOfArchive(t, archives[0])
	assert.Contains(t, manifest, "\"spool_present\": true",
		"the archive of a deployment with a gateway does not say that it has a spool")
}

// An archive of a deployment without a gateway says that it has no spool.
// The directory of a spool of the deployment without a gateway would say
// nothing: the two cases have to be told apart by the manifest.
func TestABackupOfADeploymentWithoutAGatewaySaysThatItHasNoSpool(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest},
		[]string{"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})
	require.Equal(t, 0, code, "the backup of a deployment without a gateway failed: %s", out)

	archives := publishedArchives(t, dest)
	require.Len(t, archives, 1, "the backup published no archive")
	manifest := manifestOfArchive(t, archives[0])
	assert.Contains(t, manifest, "\"spool_present\": false",
		"the archive of a deployment without a gateway does not say that it has no spool")
	assert.NotContains(t, manifest, "usage-outbox",
		"the archive of a deployment without a gateway names a file of the spool")
}

// A gateway whose spool holds no record still has a spool: the archive says
// so, and it carries no record of it.
func TestABackupOfADeploymentWithAnEmptySpoolSaysThatItHasASpool(t *testing.T) {
	h := newRestoreHarness(t)
	entries, err := os.ReadDir(filepath.Join(h.bifrost, "usage-outbox"))
	require.NoError(t, err)
	for _, entry := range entries {
		require.NoError(t, os.Remove(filepath.Join(h.bifrost, "usage-outbox", entry.Name())))
	}
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, nil)
	require.Equal(t, 0, code, "the backup of a deployment with an empty spool failed: %s", out)

	archives := publishedArchives(t, dest)
	require.Len(t, archives, 1, "the backup published no archive")
	manifest := manifestOfArchive(t, archives[0])
	assert.Contains(t, manifest, "\"spool_present\": true",
		"the archive of a deployment with an empty spool does not say that it has a spool")
	assert.NotContains(t, manifest, "usage-outbox",
		"the archive of an empty spool names a record of the spool")
}

// An archive of a deployment with a gateway whose spool is empty is
// published into a deployment that has a gateway: the two belong together,
// and the records that arrived after the backup are not a reason to refuse
// a restore of a recovery point. The records that were there are kept in the
// copy of the state before the restore.
func TestARestoreOfAnArchiveWithAnEmptySpoolIsPublished(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveOf(t, archiveWithEmptySpool)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)

	require.Equal(t, 0, code, "the publication of an archive with an empty spool failed: %s", out)
	assert.Equal(t, archivedDB, h.liveDB(t), "the live database was not replaced")
	assert.Empty(t, h.liveSpool(t), "the live spool was not replaced by the empty spool of the archive")
	assert.True(t, h.called(t, "up quota-controller"), "the controller was not started again")
	assert.True(t, h.called(t, "up bifrost"), "the gateway was not started again")

	// The records that were in the live spool are kept in the copy of the
	// state before the restore.
	safety := h.safetyCopies(t)
	require.Len(t, safety, 1, "the state before the restore was not kept")
	var kept []string
	require.NoError(t, filepath.Walk(safety[0], func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			kept = append(kept, path)
		}
		return nil
	}))
	assert.Contains(t, strings.Join(kept, "|"), "usage-outbox/event-1.json",
		"the copy of the state before the restore does not hold the records of the live spool")
}

// An archive of the old format, whose manifest does not say whether it has
// a spool, is published when it carries the files of a spool: the presence
// of the spool is told by the files of the archive.
func TestARestoreOfAnArchiveOfTheOldFormatWithASpoolIsPublished(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveOf(t, archiveWithSpoolOfTheOldFormat)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"}, nil)

	require.Equal(t, 0, code, "the publication of an archive of the old format failed: %s", out)
	assert.Equal(t, archivedDB, h.liveDB(t), "the live database was not replaced")
	assert.Equal(t, archived, h.liveSpool(t), "the live spool was not replaced")
}

// An archive of a deployment with a gateway whose spool is empty cannot be
// published into a deployment that has no gateway: the two do not belong
// together, and the refusal happens before the writers are stopped.
func TestARestoreOfAnArchiveWithAnEmptySpoolIntoADeploymentWithoutAGatewayIsRefused(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveOf(t, archiveWithEmptySpool)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})

	require.NotEqual(t, 0, code, "the publication went on without a gateway to publish the spool to: %s", out)
	assert.Contains(t, out, "the usage spool of the gateway",
		"the procedure did not say what does not belong together")
	assert.Equal(t, liveDB, h.liveDB(t), "the refused publication replaced the live database")
	assert.False(t, h.called(t, "stop quota-controller"),
		"the refused publication stopped the writers before it refused")
}

// The staged restore of an archive of the old format is published as well:
// the files of the archive tell the procedure that the archive has a spool,
// and the procedure does not need a field in the manifest to know it.
func TestTheStagingOfAnArchiveOfTheOldFormatTellsTheSpoolFromTheFiles(t *testing.T) {
	h := newRestoreHarness(t)
	h.writeArchiveOf(t, archiveWithSpoolOfTheOldFormat)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive}, nil)

	require.Equal(t, 0, code, "the staging failed: %s", out)
	assert.Contains(t, out, "staged:", "the procedure did not say where the staged restore is")
	assert.Contains(t, out, "The restore is staged",
		"the procedure did not say that the restore is staged")
	assert.False(t, strings.Contains(out, "cannot be published here"),
		"the procedure refused a staging of an archive that has a spool")
}

// The procedure does not read the manifest of the archive: the rule about
// the presence of the spool of the gateway is the rule of the code that
// reads the manifest, and a second reader of the manifest is a second rule
// that may disagree with the first about the same archive.
func TestTheRestoreDoesNotReadTheManifestOfTheArchive(t *testing.T) {
	body := stripComments(readScript(t, "restore-deployment.sh"))
	assert.NotContains(t, body, "spool_present",
		"restore-deployment.sh must not read the manifest of the archive")
	assert.NotContains(t, body, "manifest.json",
		"restore-deployment.sh must not read the manifest of the archive")
	assert.Contains(t, body, "verify-deployment-backup --spool-presence",
		"restore-deployment.sh must ask the controller about the spool of the archive")
}

// The procedure asks the controller binary whether the archive carries the
// spool of the gateway. An answer that is not one of the two words is not an
// answer: the procedure refuses the restore rather than guess, and the live
// stores and the writers are left as they were.
func TestARestoreWhoseControllerCannotAnswerAboutTheSpoolIsRefused(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_SPOOL_PRESENCE=maybe"})

	require.NotEqual(t, 0, code, "the procedure published a restore it did not understand: %s", out)
	assert.Contains(t, out, "cannot tell whether the archive",
		"the procedure did not say that it could not tell the spool of the archive")
	assert.Equal(t, liveDB, h.liveDB(t), "the refused restore replaced the live database")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the refused restore replaced the live spool")
	assert.False(t, h.called(t, "stop quota-controller"),
		"the refused restore stopped the writers before it refused")
}

// The answer of the controller is the answer the publication uses: an
// archive that the controller says carries the spool of the gateway is not
// published into a deployment that has no gateway, and the live stores of
// that deployment are left as they were.
func TestThePublicationUsesTheAnswerOfTheControllerAboutTheSpool(t *testing.T) {
	h := newRestoreHarness(t)

	code, out := h.run(t, "./restore-deployment.sh", []string{h.archive, "--publish"},
		[]string{"STUB_SPOOL_PRESENCE=yes",
			"STUB_SERVICES=quota-controller", "STUB_SERVICES_ALL=quota-controller"})

	require.NotEqual(t, 0, code, "the procedure published a spool into a deployment without a gateway: %s", out)
	assert.Contains(t, out, "the usage spool of the gateway",
		"the procedure did not say what does not belong together")
	assert.Equal(t, liveDB, h.liveDB(t), "the refused publication replaced the live database")
	assert.False(t, h.called(t, "stop quota-controller"),
		"the refused publication stopped the writers before it refused")
}
