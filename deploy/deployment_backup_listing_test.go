package deploy

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The listing of the records of the spool is the authority of the gateway on
// the records it holds, and the controller of the deployment reads it: the
// counts of the manifest are the counts of the gateway and not a guess of the
// names of the files. The procedure of the backup takes the listing from the
// tool of the gateway and hands it to the controller, and a listing that
// cannot describe the spool stops the backup before it publishes anything.

// spoolOfManifest reads the counts of the records of the spool that the
// manifest of an archive carries.
func spoolOfManifest(t *testing.T, archive string) map[string]int {
	t.Helper()
	out, err := exec.Command("tar", "-xzOf", archive, "manifest.json").Output()
	require.NoError(t, err, "read the manifest of %s", archive)
	var manifest struct {
		Spool map[string]int `json:"spool"`
	}
	require.NoError(t, json.Unmarshal(out, &manifest), "decode the manifest of %s", archive)
	return manifest.Spool
}

// The archive of a deployment with a gateway counts the records of the spool
// the way the gateway counted them: the stand-in of the controller reads the
// listing of the tool of the gateway, and the manifest carries its counts.
func TestTheBackupCountsTheRecordsOfTheSpoolTheWayTheGatewayCountedThem(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, nil)
	require.Equal(t, 0, code, "the backup failed: %s", out)

	archives := publishedArchives(t, dest)
	require.Len(t, archives, 1, "the backup published no archive")
	assert.Equal(t, map[string]int{"pending": 1, "dead": 1, "reservation": 1},
		spoolOfManifest(t, archives[0]),
		"the counts of the manifest are not the counts of the gateway")
}

// A listing that says nothing cannot describe the spool: the backup stops
// and publishes nothing instead of counting the records by the names of the
// files.
func TestABackupStopsWhenTheListingOfTheRecordsIsEmpty(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_EMPTY=1"})

	require.NotEqual(t, 0, code, "the backup published an archive it could not count: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
}

// A listing that is not a listing cannot describe the spool either.
func TestABackupStopsWhenTheListingOfTheRecordsIsNotAListing(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_INVALID=1"})

	require.NotEqual(t, 0, code, "the backup published an archive it could not count: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
}

// A listing that names a record twice cannot be read in one way only: the
// backup stops instead of publishing counts of a listing it does not
// understand.
func TestABackupStopsWhenTheListingNamesARecordTwice(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_DUP=1"})

	require.NotEqual(t, 0, code, "the backup published an archive it could not count: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
}

// A listing that names a record of another spool describes a spool that is
// not there: the backup would lose that record, and it stops instead.
func TestABackupStopsWhenTheListingNamesARecordOfAnotherSpool(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_OTHER=1"})

	require.NotEqual(t, 0, code, "the backup published an archive it could not count: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
}

// A listing that calls a record another kind than its name says cannot be
// read in one way only either: the backup stops.
func TestABackupStopsWhenTheListingCallsARecordAnotherKind(t *testing.T) {
	h := newRestoreHarness(t)
	dest := filepath.Join(h.dir, "backups")

	code, out := h.run(t, "./backup-deployment.sh", []string{dest}, []string{"STUB_LIST_KIND=dead"})

	require.NotEqual(t, 0, code, "the backup published an archive it could not count: %s", out)
	assert.Empty(t, publishedArchives(t, dest), "the backup published an archive it could not describe")
	assert.Equal(t, liveSpool, h.liveSpool(t), "the backup lost the records of the spool")
}
