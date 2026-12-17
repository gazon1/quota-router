package deploymentbackup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The presence of the spool of the gateway in an archive is a fact of its
// own. A deployment with a gateway whose spool holds no record and a
// deployment without a gateway look the same in the files of an archive, and
// a restore that cannot tell them apart either refuses a restore it should
// publish or publishes a spool into a deployment that has no gateway.

// boolOf is the value of an optional field of the manifest.
func boolOf(b *bool) bool {
	return b != nil && *b
}

// An archive of a deployment with a gateway says that it has a spool, even
// when the spool holds no record at all.
func TestAnArchiveOfADeploymentWithAGatewaySaysThatItHasASpool(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)
	require.NotNil(t, manifest.SpoolPresent, "the manifest does not say whether the deployment had a gateway")
	assert.True(t, boolOf(manifest.SpoolPresent), "the archive of a deployment with a gateway does not say that it has a spool")
	assert.True(t, manifest.HasSpool())

	verified, err := Verify(archive)
	require.NoError(t, err)
	require.NotNil(t, verified.SpoolPresent, "the verified manifest does not say whether the deployment had a gateway")
	assert.True(t, boolOf(verified.SpoolPresent), "the verified archive does not say that it has a spool")
}

// An archive of a deployment without a gateway says that it has no spool.
func TestAnArchiveOfADeploymentWithoutAGatewaySaysThatItHasNoSpool(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.NoError(t, err)
	require.NotNil(t, manifest.SpoolPresent, "the manifest does not say whether the deployment had a gateway")
	assert.False(t, boolOf(manifest.SpoolPresent), "the archive of a deployment without a gateway does not say that it has no spool")
	assert.False(t, manifest.HasSpool())

	verified, err := Verify(archive)
	require.NoError(t, err)
	assert.False(t, boolOf(verified.SpoolPresent))
}

// A gateway whose spool holds no record still has a spool: the archive says
// so, and it carries no record of it.
func TestAnArchiveOfADeploymentWithAnEmptySpoolSaysThatItHasASpool(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)
	require.NotNil(t, manifest.SpoolPresent)
	assert.True(t, boolOf(manifest.SpoolPresent), "the archive of a deployment with an empty spool does not say that it has a spool")
	assert.True(t, manifest.HasSpool())
	for _, f := range manifest.Files {
		assert.NotContains(t, f.Path, SpoolPath+"/", "the archive of an empty spool names a record of the spool")
	}
}

// The restore of an archive of a deployment with a gateway carries the spool
// of the gateway even when it holds nothing: the empty directory is what
// tells the deployment that it has a gateway.
func TestARestoreOfAnArchiveWithAnEmptySpoolCarriesTheSpool(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)

	out := filepath.Join(t.TempDir(), "staged")
	manifest, err := Restore(archive, out)
	require.NoError(t, err)
	assert.True(t, manifest.HasSpool())
	entries, err := os.ReadDir(filepath.Join(out, filepath.FromSlash(SpoolPath)))
	require.NoError(t, err, "the restore of a deployment with a gateway carries no spool")
	assert.Empty(t, entries, "the spool of the restore holds a record that the archive does not have")
}

// The restore of an archive of a deployment without a gateway carries no
// spool: the directory of a spool that does not exist would tell the
// deployment that it has a gateway.
func TestARestoreOfAnArchiveWithoutASpoolCarriesNoSpool(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.NoError(t, err)

	out := filepath.Join(t.TempDir(), "staged")
	manifest, err := Restore(archive, out)
	require.NoError(t, err)
	assert.False(t, manifest.HasSpool())
	_, err = os.Stat(filepath.Join(out, filepath.FromSlash(SpoolPath)))
	require.Error(t, err, "the restore of a deployment without a gateway carries a spool")
}

// An archive of the old format, whose manifest carries no version, is
// refused with a message that names the reason and the way out: the archive
// was made by an older controller, and the reader of an archive does not
// guess the shape of a manifest it does not know (issue #265).
func TestAnArchiveOfTheOldFormatIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	raw, err := json.Marshal(&Manifest{BackupID: "backup-1",
		CreatedAt:  "2026-12-16T00:00:00Z",
		Controller: ControllerInfo{Revision: "r", SchemaVersion: 1},
		Files: []FileEntry{
			entry(ControllerPath, db),
		},
	})
	require.NoError(t, err)
	writeArchiveWithRawManifest(t, archive, string(raw), []archiveFile{{ControllerPath, db}})

	_, err = Verify(archive)
	require.Error(t, err, "an archive of the old format is refused")
	assert.Contains(t, err.Error(), "carries no version", "the refusal does not name the reason")
	assert.Contains(t, err.Error(), "older controller", "the refusal does not name the way out")
}

// A manifest of the version of this build that does not say whether the
// deployment had a gateway is refused as well: the reader does not derive
// the presence of the spool from the files of the archive (issue #265).
func TestAManifestWithoutTheExplicitPresenceOfTheSpoolIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	raw, err := json.Marshal(&Manifest{ManifestVersion: CurrentManifestVersion, BackupID: "backup-1",
		CreatedAt:  "2026-12-16T00:00:00Z",
		Controller: ControllerInfo{Revision: "r", SchemaVersion: 1}, Files: []FileEntry{
			entry(ControllerPath, db),
		}})
	require.NoError(t, err)
	writeArchiveWithRawManifest(t, archive, string(raw), []archiveFile{{ControllerPath, db}})

	_, err = Verify(archive)
	require.Error(t, err, "a manifest without the presence of the spool is refused")
	assert.Contains(t, err.Error(), "gateway", "the refusal does not name what the manifest does not say")
}

// A manifest that says the deployment had no gateway and that names a file
// of the spool of the gateway describes two archives at once: it is refused.
func TestAnArchiveThatSaysItHasNoSpoolAndCarriesOneIsRefused(t *testing.T) {
	db := []byte("the database")
	record := []byte("{}")
	no := false
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", SpoolPresent: &no,
		Files: []FileEntry{
			entry(ControllerPath, db),
			entry(SpoolPath+"/event-1.json", record),
		},
		Spool: map[string]int{"pending": 1},
	}, 1, []archiveFile{{ControllerPath, db}, {SpoolPath + "/event-1.json", record}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive that says it has no spool and carries one is refused")
	assert.Contains(t, err.Error(), "no gateway")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "the refused archive is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote nothing")
}

// A file of the spool that is replaced while it is read is refused: the
// backup does not archive a file that changed under it.
func TestABackupRefusesASpoolRecordThatWasReplacedWhileItWasRead(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	record := filepath.Join(spool, "event-1.json")
	require.NoError(t, os.WriteFile(record, []byte("{}"), 0o600))

	// The file outside the spool, with a content of its own.
	outside := filepath.Join(dir, "outside-secret.txt")
	secret := []byte("the secret of the operator")
	require.NoError(t, os.WriteFile(outside, secret, 0o600))

	// The name of the record is given to a link that points out of the
	// spool while the backup is reading it.
	backupHooks.spoolFileOpened = func(name string) {
		require.NoError(t, os.Remove(record))
		require.NoError(t, os.Symlink(outside, record))
	}
	defer func() { backupHooks.spoolFileOpened = nil }()

	archive := filepath.Join(dir, "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a record that was replaced while it was read is refused")
	assert.Contains(t, err.Error(), "replaced", "the failure does not name the reason")

	_, err = os.Stat(archive)
	require.Error(t, err, "the backup published an archive of a spool that changed under it")

	content, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, secret, content, "the file outside the spool was touched")
}

// The archive is written from the copy of the record and never from the
// file of the spool: a file that is replaced after it was copied does not
// change what the archive holds.
func TestTheArchiveIsWrittenFromTheCopyOfTheRecordAndNotFromTheFile(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	record := filepath.Join(spool, "event-1.json")
	require.NoError(t, os.WriteFile(record, []byte("the record of the spool"), 0o600))

	// The file outside the spool, with a content of its own.
	outside := filepath.Join(dir, "outside-secret.txt")
	secret := []byte("the secret of the operator")
	require.NoError(t, os.WriteFile(outside, secret, 0o600))

	// The name of the record is given to a link that points out of the
	// spool after the record was copied.
	backupHooks.spoolFileCopied = func(name string) {
		require.NoError(t, os.Remove(record))
		require.NoError(t, os.Symlink(outside, record))
	}
	defer func() { backupHooks.spoolFileCopied = nil }()

	archive := filepath.Join(dir, "deployment.tar.gz")
	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)

	entry, ok := manifestEntry(manifest, SpoolPath+"/event-1.json")
	require.True(t, ok, "the archive does not hold the record of the spool")
	assert.Equal(t, int64(len("the record of the spool")), entry.Size)
	assert.NotEqual(t, entry.SHA256, "", "the record of the spool has no checksum")

	// The archive holds the record as it was copied, and not the content
	// of the file the name points at now.
	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(SpoolPath), "event-1.json"))
	require.NoError(t, err)
	assert.Equal(t, "the record of the spool", string(content), "the archive holds another content than the one it measured")
	assert.NotContains(t, string(content), "secret")
}

// A backup that cannot verify the archive it has written publishes
// nothing: an archive that cannot be restored is not a recovery point.
func TestABackupRefusesToPublishAnArchiveItCannotVerify(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	backupHooks.archiveWritten = func(path string) {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("this is not an archive"), 0o600))
		_ = raw
	}
	defer func() { backupHooks.archiveWritten = nil }()

	_, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.Error(t, err, "a backup that cannot verify its archive reports it")
	assert.Contains(t, err.Error(), "cannot be verified")

	_, err = os.Stat(archive)
	require.Error(t, err, "the backup published an archive it cannot verify")
}
