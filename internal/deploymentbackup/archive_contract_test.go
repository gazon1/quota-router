package deploymentbackup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The verification of an archive and its extraction are one operation: the
// content that is written out is the content that was checked.
//
// The archive is replaced under another name between the two, which is what a
// caller of the package cannot do by accident: the restore writes the
// content that was verified and not the content of the archive that took the
// name of the one that was verified.
func TestTheRestoreWritesTheContentThatWasVerified(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.NoError(t, err)

	// Another archive of another moment, which takes the name of the one
	// that was verified.
	other := filepath.Join(t.TempDir(), "other.tar.gz")
	writeArchiveOf(t, other, &Manifest{
		BackupID:  "backup-2",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files:     []FileEntry{entry(ControllerPath, []byte("the other database"))},
	}, 1, []archiveFile{{ControllerPath, []byte("the other database")}})

	// The checksum of the database of the archive that is about to be
	// verified.
	verified, err := Verify(archive)
	require.NoError(t, err)
	entry, ok := manifestEntry(verified, ControllerPath)
	require.True(t, ok)

	out := filepath.Join(t.TempDir(), "staged")
	_, err = restoreArchive(archive, out, &restoreHooks{afterVerify: func() {
		require.NoError(t, os.Rename(other, archive))
	}})
	require.NoError(t, err)

	// The staged copy holds the database of the archive that was verified:
	// the one that took its name afterwards is not what was checked.
	staged := filepath.Join(out, ControllerPath)
	require.FileExists(t, staged)
	sum, err := fileDigest(staged)
	require.NoError(t, err)
	assert.Equal(t, entry.SHA256, sum,
		"the restore wrote a database that was not the one that was verified")
}

// An archive that is changed under the handle that reads it is caught while
// it is written out: the file that lands on the disk is checked against the
// checksum the manifest says, and a restore that cannot prove its content
// publishes nothing.
func TestTheRestoreRefusesAnArchiveThatChangesUnderIt(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.NoError(t, err)

	// Another archive of another moment, which takes the content of the one
	// that was verified.
	other := filepath.Join(t.TempDir(), "other.tar.gz")
	writeArchiveOf(t, other, &Manifest{
		BackupID:  "backup-2",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files:     []FileEntry{entry(ControllerPath, []byte("the other database"))},
	}, 1, []archiveFile{{ControllerPath, []byte("the other database")}})

	out := filepath.Join(t.TempDir(), "staged")
	_, err = restoreArchive(archive, out, &restoreHooks{afterVerify: func() {
		// The archive is changed in place: the name still holds it and the
		// handle of the restore still holds the same file, but the content
		// is another one.
		raw, err := os.ReadFile(other)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(archive, raw, 0o600))
	}})
	require.Error(t, err, "an archive that changes under the restore is refused")
	assert.NoFileExists(t, out, "the refused restore published something")
}

// A manifest without the identity of the backup describes nothing that can
// be checked: it is refused.
func TestAManifestWithoutTheIdentityOfTheBackupIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{CreatedAt: "2026-12-16T00:00:00Z"}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest without the identity of the backup is refused")
}

// A manifest without a moment cannot say when the backup was taken, and a
// backup of an unknown moment is not a recovery point.
func TestAManifestWithoutAMomentIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", CreatedAt: "yesterday"}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest without a moment is refused")
}

// A manifest that names a path outside of the shape of the archive describes
// something that is not a backup of the deployment: the archive of a backup
// holds the database of the controller and the files of the spool, and
// nothing else.
func TestAManifestThatNamesAPathOutsideOfTheArchiveIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{
		BackupID:  "backup-1",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files: []FileEntry{
			entry(ControllerPath, db),
			entry("config/api-key.json", []byte("{}")),
		},
	}, 1, []archiveFile{{ControllerPath, db}, {"config/api-key.json", []byte("{}")}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest that names a path outside of the archive is refused")
	assert.Contains(t, err.Error(), "config/api-key.json")
}

// The counts of the manifest have to agree with the files it names: a
// manifest that counts records the archive does not hold describes a spool
// that is not there.
func TestAManifestWhoseCountsDoNotAgreeWithItsFilesIsRefused(t *testing.T) {
	db := []byte("the database")
	record := []byte("{}")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{
		BackupID:  "backup-1",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files: []FileEntry{
			entry(ControllerPath, db),
			entry(SpoolPath+"/event-1.json", record),
		},
		Spool: map[string]int{"pending": 2},
	}, 1, []archiveFile{{ControllerPath, db}, {SpoolPath + "/event-1.json", record}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest whose counts do not agree with its files is refused")
	assert.Contains(t, err.Error(), "records of the spool")
}

// A record of the spool that the manifest does not count is a record the
// manifest cannot describe: it is refused as well.
func TestAManifestThatDoesNotCountARecordOfItsFilesIsRefused(t *testing.T) {
	db := []byte("the database")
	record := []byte("{}")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{
		BackupID:  "backup-1",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files: []FileEntry{
			entry(ControllerPath, db),
			entry(SpoolPath+"/event-1.json", record),
		},
	}, 1, []archiveFile{{ControllerPath, db}, {SpoolPath + "/event-1.json", record}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest that does not count a record of its files is refused")
}

// A listing that does not name every record of the spool cannot describe the
// spool: the counts of the manifest would be a guess, and a backup that
// publishes a guess is not a recovery point.
func TestABackupRefusesAListingThatDoesNotNameEveryRecordOfTheSpool(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-2.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		"[{\"name\":\"event-1.json\",\"kind\":\"pending\"}]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.Error(t, err, "a listing that does not name every record stops the backup")
	assert.Contains(t, err.Error(), "event-2.json", "the backup did not name the record it could not count")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A record that the listing of the gateway names and the spool does not hold
// would be lost by the backup: the backup stops instead of publishing an
// archive that does not hold it.
func TestABackupRefusesAListingThatNamesARecordTheSpoolDoesNotHold(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		"[{\"name\":\"event-1.json\",\"kind\":\"pending\"},{\"name\":\"event-9.json\",\"kind\":\"pending\"}]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.Error(t, err, "a listing that names a record of another spool stops the backup")
	assert.Contains(t, err.Error(), "event-9.json", "the backup did not name the record it would have lost")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A listing that names a record twice cannot be read in one way only: the
// counts of the manifest would be a guess, and the backup stops instead of
// publishing counts of a listing it does not understand.
//
// The listing of the gateway is the authority on the records of the spool, and
// the comparison of it with the files of the spool is a contract of its own:
// every way the listing can disagree with the spool stops the backup.
func TestABackupRefusesAListingThatNamesARecordTwice(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		"[{\"name\":\"event-1.json\",\"kind\":\"pending\"},{\"name\":\"event-1.json\",\"kind\":\"pending\"}]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.Error(t, err, "a listing that names a record twice stops the backup")
	assert.Contains(t, err.Error(), "twice",
		"the backup did not say that the listing cannot be read in one way only")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A listing that calls a record another kind than its name says cannot be
// read in one way only: the backup stops.
func TestABackupRefusesAListingThatCallsARecordAnotherKind(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		"[{\"name\":\"event-1.json\",\"kind\":\"dead\"}]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.Error(t, err, "a listing that calls a record another kind stops the backup")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// The files of the spool that are not records are kept by the backup: a
// marker of the state and the state file itself are evidence, and a backup
// never throws a file of the spool away. They are not counted as records
// though: the listing of the gateway is the authority on the records.
func TestABackupKeepsTheFilesOfTheSpoolThatAreNotRecords(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "status.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "released-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		"[{\"name\":\"event-1.json\",\"kind\":\"pending\"}]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"pending": 1}, manifest.Spool,
		"the counts of the manifest are the counts of the gateway")
	assert.Len(t, manifest.Files, 4, "a file of the spool was thrown away by the backup")

	verified, err := Verify(archive)
	require.NoError(t, err)
	assert.Len(t, verified.Files, 4, "the archive does not hold every file of the spool")
	for _, name := range []string{"event-1.json", "status.json", "released-1.json"} {
		_, ok := manifestEntry(verified, SpoolPath+"/"+name)
		assert.True(t, ok, "the archive does not hold %s", name)
	}
	// The files that are not records are named to the operator: they are
	// kept, and they are not counted as records.
	assert.Equal(t, []string{"released-1.json", "status.json"}, verified.SpoolFilesThatAreNotRecords(),
		"the files of the spool that are not records are not named")
}

// The spool of the gateway holds files, and a backup of the deployment holds
// the content of those files. It must not hold the content of a file that is
// somewhere else: a symbolic link in the spool would take a file out of the
// deployment into the archive, and the archive of a deployment carries the
// data of the deployment and nothing else.
//
// The backup stops there instead of publishing an archive that holds the
// content of a file it cannot describe, and the file outside the spool is not
// touched.
func TestABackupDoesNotFollowASymbolicLinkOutOfTheSpool(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))

	// The file outside the spool, with a content of its own.
	outside := filepath.Join(dir, "outside-secret.txt")
	secret := []byte("the secret of the operator")
	require.NoError(t, os.WriteFile(outside, secret, 0o600))

	// The link that points at it, and the link that points nowhere.
	require.NoError(t, os.Symlink(outside, filepath.Join(spool, "event-2.json")))
	require.NoError(t, os.Symlink(filepath.Join(dir, "nowhere.json"), filepath.Join(spool, "event-3.json")))

	archive := filepath.Join(dir, "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool with a symbolic link in it is not a spool a backup can take")
	assert.Contains(t, err.Error(), "symbolic link", "the failure does not name the reason")

	// No archive was published.
	_, err = os.Stat(archive)
	require.Error(t, err, "the backup published an archive of a spool it could not take")

	// The file outside the spool is untouched.
	content, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, secret, content, "the file outside the spool was touched")
}

// A symbolic link that points at a directory is a link as well: the backup
// does not follow it, and it does not take the content of the directory it
// points at either.
func TestABackupDoesNotFollowASymbolicLinkToADirectory(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))

	outside := filepath.Join(dir, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("the secret of the operator"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(spool, "event-2.json")))

	archive := filepath.Join(dir, "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool with a symbolic link in it is not a spool a backup can take")
	_, err = os.Stat(archive)
	require.Error(t, err, "the backup published an archive of a spool it could not take")
}

// A spool without a symbolic link is taken as it is: every regular file of
// it, including the markers of the gateway that are not records.
func TestABackupTakesEveryRegularFileOfTheSpool(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "released-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "status.json"), []byte("{}"), 0o600))

	archive := filepath.Join(dir, "deployment.tar.gz")
	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)
	assert.Len(t, manifest.Files, 4, "a file of the spool was thrown away by the backup")

	verified, err := Verify(archive)
	require.NoError(t, err)
	for _, name := range []string{"event-1.json", "released-1.json", "status.json"} {
		_, ok := manifestEntry(verified, SpoolPath+"/"+name)
		assert.True(t, ok, "the archive does not hold %s", name)
	}
}
