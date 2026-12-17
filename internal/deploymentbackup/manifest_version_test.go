package deploymentbackup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The version of the manifest names its shape, and this build speaks one
// shape only: the one it writes. A manifest of another version is refused
// with a message that names the reason, and it is never read with a rule of
// its own (issue #265).
//
// The reasons are kept apart, because the operator has to know what to do:
// an archive of an older controller is recreated or read by a newer
// controller, an archive of a newer controller is read by a newer
// controller, and an archive of a version this build does not know is not
// read at all.
func TestAManifestOfAVersionThisBuildDoesNotSpeakIsRefusedWithItsReason(t *testing.T) {
	require.Greater(t, CurrentManifestVersion, 1,
		"the version of this build is the first one: there is no older version to refuse")
	db := []byte("the database")

	cases := []struct {
		name    string
		version int
		reason  string
	}{
		{name: "a manifest without a version", version: 0, reason: "carries no version"},
		{name: "a manifest with a negative version", version: -1, reason: "not a version"},
		{name: "a manifest of an older version", version: CurrentManifestVersion - 1, reason: "does not know"},
		{name: "a manifest of a newer version", version: CurrentManifestVersion + 1, reason: "newer controller"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := manifestOfVersion(t, tc.version, db)
			archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
			writeArchiveWithRawManifest(t, archive, manifest, []archiveFile{{ControllerPath, db}})

			_, err := Verify(archive)
			require.Error(t, err, "a manifest of a version this build does not speak is read")
			assert.Contains(t, err.Error(), tc.reason, "the refusal does not name the reason")
		})
	}
}

// The restore is a path of its own, and it reads the manifest of the
// archive like the verification does: an archive of a version this build
// does not speak is refused there as well, and nothing is written out of it.
func TestARestoreOfAnArchiveOfAVersionThisBuildDoesNotSpeakIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveWithRawManifest(t, archive, manifestOfVersion(t, CurrentManifestVersion+1, db),
		[]archiveFile{{ControllerPath, db}})
	out := filepath.Join(t.TempDir(), "staged")

	_, err := Restore(archive, out)
	require.Error(t, err, "a manifest of a version this build does not speak is restored")
	assert.Contains(t, err.Error(), "newer controller", "the refusal does not name the reason")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote something out")
}

// The version of this build is read: the shape of the manifest is the one
// the reader knows, and the archive is verified.
func TestAManifestOfTheVersionOfThisBuildIsRead(t *testing.T) {
	db := []byte("the database")
	manifest := manifestOfVersion(t, CurrentManifestVersion, db)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveWithRawManifest(t, archive, manifest, []archiveFile{{ControllerPath, db}})

	verified, err := Verify(archive)
	require.NoError(t, err, "a manifest of the version of this build is refused")
	assert.Equal(t, CurrentManifestVersion, verified.ManifestVersion)
}

// manifestOfVersion writes the manifest of an archive of the given version.
//
// The manifest is written as a document and not as a struct, because a
// struct omits a version of zero and a manifest without a version is one of
// the cases of the table.
func manifestOfVersion(t *testing.T, version int, db []byte) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"manifest_version": version,
		"backup_id":        "backup-1",
		"created_at":       "2026-12-16T00:00:00Z",
		"controller":       map[string]any{"revision": "r", "schema_version": 1},
		"files":            []FileEntry{entry(ControllerPath, db)},
		"spool_present":    false,
	})
	require.NoError(t, err)
	return string(raw)
}
