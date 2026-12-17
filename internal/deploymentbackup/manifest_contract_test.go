package deploymentbackup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The manifest of an archive and the archive itself have to describe one
// and the same backup in one way only. Every rule of that is proved here,
// so that a change that weakens one of them is caught by a test and not by
// an operator who restores an archive that cannot be restored (issue #266).
func TestTheManifestAndTheArchiveDescribeOneBackupInOneWayOnly(t *testing.T) {
	controller := []byte("the database of the controller")
	record := []byte("{}")
	controllerEntry := entry(ControllerPath, controller)
	recordEntry := entry(SpoolPath+"/event-1.json", record)

	// The manifest of a backup that is whole: it is the shape of every
	// other case below, and the case itself has to be refused by nothing.
	whole := &Manifest{
		ManifestVersion: CurrentManifestVersion,
		BackupID:        "backup-1",
		CreatedAt:       "2026-12-16T00:00:00Z",
		Files:           []FileEntry{controllerEntry, recordEntry},
		Spool:           map[string]int{"pending": 1},
	}
	present := true
	whole.SpoolPresent = &present

	cases := []struct {
		name string
		// manifest is the manifest of the archive under test. A nil
		// manifest means the text of the manifest, which is the only way
		// to write a manifest that a Go struct cannot hold.
		manifest *Manifest
		text     string
		files    []archiveFile
		// want is the reason the archive is refused for.
		want string
	}{
		{
			name: "the manifest carries no version",
			text: fmt.Sprintf(`{"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",`+
				`"spool_present":true,`+
				`"files":[{"path":%q,"size":%d,"sha256":%q}]}`,
				ControllerPath, controllerEntry.Size, controllerEntry.SHA256),
			files: []archiveFile{{ControllerPath, controller}},
			want:  "carries no version",
		},
		{
			name: "the manifest carries a version this build does not know",
			manifest: func() *Manifest {
				m := *whole
				m.ManifestVersion = CurrentManifestVersion + 1
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "newer controller",
		},
		{
			name: "the manifest of the current version does not say whether the deployment had a gateway",
			text: fmt.Sprintf(`{"manifest_version":%d,"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",`+
				`"files":[{"path":%q,"size":%d,"sha256":%q}]}`,
				CurrentManifestVersion, ControllerPath, controllerEntry.Size, controllerEntry.SHA256),
			files: []archiveFile{{ControllerPath, controller}},
			want:  "does not say whether the deployment had a gateway",
		},
		{
			name: "the manifest carries a key twice",
			text: fmt.Sprintf(`{"manifest_version":%d,"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",`+
				`"spool_present":true,"spool_present":false,`+
				`"files":[{"path":%q,"size":%d,"sha256":%q}]}`,
				CurrentManifestVersion, ControllerPath, controllerEntry.Size, controllerEntry.SHA256),
			files: []archiveFile{{ControllerPath, controller}},
			want:  "ambiguous",
		},
		{
			name: "the manifest names a file twice",
			manifest: func() *Manifest {
				m := *whole
				m.Files = []FileEntry{controllerEntry, controllerEntry}
				m.Spool = map[string]int{}
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}},
			want:  "twice",
		},
		{
			name: "the archive carries a file the manifest does not name",
			manifest: func() *Manifest {
				m := *whole
				m.Files = []FileEntry{controllerEntry}
				m.Spool = map[string]int{}
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "which the manifest does not name",
		},
		{
			name:     "the archive misses a file the manifest names",
			manifest: whole,
			files:    []archiveFile{{ControllerPath, controller}},
			want:     "is incomplete",
		},
		{
			name: "the size of a file does not match the manifest",
			manifest: func() *Manifest {
				m := *whole
				m.Files = []FileEntry{controllerEntry, recordEntry}
				m.Files[0].Size = controllerEntry.Size + 1
				m.Spool = map[string]int{"pending": 1}
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "the manifest says",
		},
		{
			name: "the checksum of a file does not match the manifest",
			manifest: func() *Manifest {
				m := *whole
				m.Files = []FileEntry{controllerEntry, recordEntry}
				m.Files[0].SHA256 = entry("other", []byte("another content")).SHA256
				m.Spool = map[string]int{"pending": 1}
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "does not match its checksum",
		},
		{
			name: "the manifest names no database of the controller",
			manifest: func() *Manifest {
				m := *whole
				m.Files = []FileEntry{recordEntry}
				m.Spool = map[string]int{"pending": 1}
				return &m
			}(),
			files: []archiveFile{{SpoolPath + "/event-1.json", record}},
			want:  ControllerPath,
		},
		{
			name: "the manifest says the deployment had no gateway and names a file of the spool",
			manifest: func() *Manifest {
				m := *whole
				no := false
				m.SpoolPresent = &no
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "says the deployment had no gateway",
		},
		{
			name: "the counts of the records of the spool do not match its files",
			manifest: func() *Manifest {
				m := *whole
				m.Spool = map[string]int{"pending": 2}
				return &m
			}(),
			files: []archiveFile{{ControllerPath, controller}, {SpoolPath + "/event-1.json", record}},
			want:  "records of the spool",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
			if tc.text != "" {
				writeArchiveWithRawManifest(t, archive, tc.text, tc.files)
			} else {
				writeArchiveOf(t, archive, tc.manifest, 1, tc.files)
			}

			_, err := Verify(archive)
			require.Error(t, err, "the archive is not refused")
			assert.Contains(t, err.Error(), tc.want,
				"the refusal does not name the reason")

			// An archive that cannot be verified cannot be restored
			// either: the restore of it would publish a deployment that
			// does not describe itself.
			out := filepath.Join(t.TempDir(), "staged")
			_, err = Restore(archive, out)
			require.Error(t, err, "the archive is restored")
			_, err = os.Stat(out)
			assert.Error(t, err, "the refused restore wrote something")
		})
	}
}

// A manifest that describes the archive it belongs to is not refused: the
// rules above are rules about a broken archive and not about every archive.
func TestAManifestThatDescribesItsArchiveIsAccepted(t *testing.T) {
	controller := []byte("the database of the controller")
	record := []byte("{}")
	present := true
	manifest := &Manifest{
		ManifestVersion: CurrentManifestVersion,
		BackupID:        "backup-1",
		CreatedAt:       "2026-12-16T00:00:00Z",
		Files:           []FileEntry{entry(ControllerPath, controller), entry(SpoolPath+"/event-1.json", record)},
		Spool:           map[string]int{"pending": 1},
		SpoolPresent:    &present,
	}
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, manifest, 1, []archiveFile{
		{ControllerPath, controller},
		{SpoolPath + "/event-1.json", record},
	})

	verified, err := Verify(archive)
	require.NoError(t, err, "the archive of a whole backup is refused")
	assert.Equal(t, manifest.Files, verified.Files)
	assert.True(t, verified.HasSpool(), "the archive carries the spool of the gateway")

	raw, err := json.Marshal(verified)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "spool_present",
		"the manifest of the current version does not say whether the deployment had a gateway")
}
