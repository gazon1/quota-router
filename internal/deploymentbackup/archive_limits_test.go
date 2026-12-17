package deploymentbackup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lowerBounds lowers the bounds of the content of an archive for the sake of
// one test, so that the rules of the bounds are proved without writing a
// file of many gigabytes. The bounds of a deployment are put back when the
// test is over.
func lowerBounds(t *testing.T, entry, total int64) {
	t.Helper()
	oldEntry, oldTotal := maxEntrySize, maxTotalSize
	maxEntrySize, maxTotalSize = entry, total
	t.Cleanup(func() {
		maxEntrySize, maxTotalSize = oldEntry, oldTotal
	})
}

// rawTarHeader builds the block of the header of a tar entry whose content is
// not there: the shape of an archive whose headers announce more than the
// archive holds.
func rawTarHeader(name string, size int64) []byte {
	block := make([]byte, 512)
	copy(block[0:100], name)
	copy(block[100:108], []byte("0000644\x00"))
	copy(block[108:116], []byte("0000000\x00"))
	copy(block[116:124], []byte("0000000\x00"))
	copy(block[124:136], []byte(fmt.Sprintf("%011o\x00", size)))
	copy(block[136:148], []byte("00000000000\x00"))
	block[156] = '0'
	copy(block[257:263], []byte("ustar\x00"))
	copy(block[263:265], []byte("00"))
	for i := 148; i < 156; i++ {
		block[i] = ' '
	}
	sum := 0
	for _, b := range block {
		sum += int(b)
	}
	copy(block[148:156], []byte(fmt.Sprintf("%06o\x00 ", sum)))
	return block
}

// writeArchiveOfSizes writes an archive whose entries announce the given
// sizes and whose content is not there: the shape of an archive whose headers
// announce more than the archive holds.
//
// The headers are written by hand, because the tar writer of the standard
// library insists on the content it announced.
func writeArchiveOfSizes(t *testing.T, path string, manifest *Manifest, sizes []int64) {
	t.Helper()
	if manifest.ManifestVersion == 0 {
		manifest.ManifestVersion = CurrentManifestVersion
	}
	if manifest.SpoolPresent == nil {
		present := len(sizes) > 1
		manifest.SpoolPresent = &present
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(raw))}))
	_, err = tw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, tw.Flush())
	for i, size := range sizes {
		name := ControllerPath
		if i > 0 {
			name = SpoolPath + "/event-1.json"
		}
		_, err = gz.Write(rawTarHeader(name, size))
		require.NoError(t, err)
	}
	// The content that was announced is not written: the archive ends here.
	_ = gz.Close()
}

// An archive whose entry announces more content than a backup of a
// deployment may hold is refused before the content is read: an archive that
// announces a file of many gigabytes is not a backup of a deployment, and
// the reader of it does not write what it announced to the disk.
func TestAnArchiveWithAnImpossibleFileIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOfSizes(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, []int64{maxEntrySize + 1})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with an impossible file is refused")
	assert.Contains(t, err.Error(), "bytes")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "an archive with an impossible file is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore published something")
}

// An archive that announces more content altogether than a backup of a
// deployment may hold is refused as well: the bound of the whole content is
// the bound of what the reader writes to the disk, and the reader of a tar
// archive writes at most what the headers announce.
func TestAnArchiveWithTooMuchContentIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	sizes := []int64{maxTotalSize + 1}
	writeArchiveOfSizes(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, sizes)

	_, err := Verify(archive)
	require.Error(t, err, "an archive with too much content is refused")
	assert.Contains(t, err.Error(), "more content")
}

// A manifest that declares a file of an impossible size describes an archive
// nobody can hold, and it is refused before the archive is read.
func TestAManifestWithAnImpossibleFileIsRefused(t *testing.T) {
	db := []byte("the database")
	impossible := entry(ControllerPath, db)
	impossible.Size = maxEntrySize + 1
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{impossible}}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest with an impossible file is refused")
	assert.Contains(t, err.Error(), "bytes")
}

// An archive that is not a gzip stream at all is refused: it is not a
// backup, and nothing of it is restored.
func TestAnArchiveThatIsNotCompressedIsRefused(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	require.NoError(t, os.WriteFile(archive, []byte("this is not an archive"), 0o600))

	_, err := Verify(archive)
	require.Error(t, err, "an archive that is not compressed is refused")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "an archive that is not compressed is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore published something")
}

// A gzip stream that was cut in half is refused as well: the archive is
// incomplete, and a restore that reads half of it restores half of it.
func TestATruncatedArchiveIsRefused(t *testing.T) {
	db := []byte("the database")
	whole := filepath.Join(t.TempDir(), "whole.tar.gz")
	writeArchiveOf(t, whole, &Manifest{BackupID: "backup-1", Files: []FileEntry{entry(ControllerPath, db)}}, 1,
		[]archiveFile{{ControllerPath, db}})
	raw, err := os.ReadFile(whole)
	require.NoError(t, err)

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	require.NoError(t, os.WriteFile(archive, raw[:len(raw)/2], 0o600))

	_, err = Verify(archive)
	require.Error(t, err, "a truncated archive is refused")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "a truncated archive is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore published something")
}

// A gzip stream that holds something else than a tar archive is refused: the
// reader of it cannot read it in one way only.
func TestAnArchiveWithoutATarStreamIsRefused(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	out, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	gz := gzip.NewWriter(out)
	_, err = gz.Write([]byte("this is not a tar archive"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, out.Close())

	_, err = Verify(archive)
	require.Error(t, err, "an archive without a tar stream is refused")
	assert.Contains(t, err.Error(), "corrupt")
}

// The bounds of the archive do not touch the archives of a real deployment:
// the backup and the restore of a deployment with a spool still work.
func TestTheBoundsOfTheArchiveDoNotTouchTheArchivesOfADeployment(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)

	_, err = Verify(archive)
	require.NoError(t, err)

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.NoError(t, err)
	assert.DirExists(t, filepath.Join(out, SpoolPath), "the restore holds no spool")
}

// A spool record that cannot be part of a backup of the deployment is
// refused before it is copied: the disk of the operator does not hold a copy
// of a file that the archive would refuse anyway.
func TestABackupRefusesASpoolRecordThatIsTooBigBeforeItIsCopied(t *testing.T) {
	lowerBounds(t, 1<<20, 16<<20)
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), make([]byte, 2<<20), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	copied := []string{}
	copying := []string{}
	written := false
	backupHooks.spoolFileCopying = func(name string) { copying = append(copying, name) }
	backupHooks.spoolFileCopied = func(name string) { copied = append(copied, name) }
	backupHooks.archiveWritten = func(path string) { written = true }
	t.Cleanup(func() {
		backupHooks.spoolFileCopying = nil
		backupHooks.spoolFileCopied = nil
		backupHooks.archiveWritten = nil
	})

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool record that does not fit stops the backup")
	assert.Contains(t, err.Error(), "bytes")
	assert.Empty(t, copying, "the content of the record was copied before the backup refused it")
	assert.Empty(t, copied, "the record was copied before the backup refused it")
	assert.False(t, written, "the archive was written before the backup refused it")
	assert.NoFileExists(t, archive, "the backup published an archive it could not hold")
}

// The bound of the whole content is a bound of the database and of the spool
// together: a spool whose files are small enough and that holds more content
// than a backup of the deployment may hold is refused as well, and the file
// that would pass the bound is refused before it is copied.
func TestABackupRefusesASpoolThatHoldsMoreContentThanTheBackupMayHold(t *testing.T) {
	lowerBounds(t, 16<<20, 1<<20)
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), make([]byte, 450<<10), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-2.json"), make([]byte, 450<<10), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	copied := []string{}
	copying := []string{}
	written := false
	backupHooks.spoolFileCopying = func(name string) { copying = append(copying, name) }
	backupHooks.spoolFileCopied = func(name string) { copied = append(copied, name) }
	backupHooks.archiveWritten = func(path string) { written = true }
	t.Cleanup(func() {
		backupHooks.spoolFileCopying = nil
		backupHooks.spoolFileCopied = nil
		backupHooks.archiveWritten = nil
	})

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool that holds too much content stops the backup")
	assert.Contains(t, err.Error(), "more content")
	assert.Equal(t, []string{"event-1.json"}, copying,
		"the record that would pass the bound was copied before the backup refused it")
	assert.Equal(t, []string{"event-1.json"}, copied,
		"the content of the spool was not counted as the files were copied")
	assert.False(t, written, "the archive was written before the backup refused it")
	assert.NoFileExists(t, archive, "the backup published an archive it could not hold")
}

// The database is measured before the spool is copied: a database that
// cannot be part of a backup of the deployment is refused before the spool
// is copied and before the archive is written.
func TestABackupRefusesADatabaseThatIsTooBigBeforeItIsCopied(t *testing.T) {
	lowerBounds(t, 1, 16<<20)
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	copied := []string{}
	copying := []string{}
	written := false
	backupHooks.spoolFileCopying = func(name string) { copying = append(copying, name) }
	backupHooks.spoolFileCopied = func(name string) { copied = append(copied, name) }
	backupHooks.archiveWritten = func(path string) { written = true }
	t.Cleanup(func() {
		backupHooks.spoolFileCopying = nil
		backupHooks.spoolFileCopied = nil
		backupHooks.archiveWritten = nil
	})

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a database that does not fit stops the backup")
	assert.Contains(t, err.Error(), "database of the controller")
	assert.Empty(t, copying, "the spool was copied before the backup refused the database")
	assert.Empty(t, copied, "the spool was copied before the backup refused the database")
	assert.False(t, written, "the archive was written before the backup refused it")
	assert.NoFileExists(t, archive, "the backup published an archive it could not hold")
}

// A record that grows while it is copied is refused: the copy reads at most
// the size that was measured, so a file that changed under the backup cannot
// pass the bound of a backup of the deployment.
func TestABackupRefusesASpoolRecordThatGrowsWhileItIsCopied(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	record := filepath.Join(spool, "event-1.json")
	require.NoError(t, os.WriteFile(record, []byte("0123456789"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	copying := []string{}
	copied := []string{}
	written := false
	backupHooks.spoolFileCopying = func(name string) {
		copying = append(copying, name)
		f, err := os.OpenFile(record, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		f.Write([]byte("the record grew under the backup"))
		f.Close()
	}
	backupHooks.spoolFileCopied = func(name string) { copied = append(copied, name) }
	backupHooks.archiveWritten = func(path string) { written = true }
	t.Cleanup(func() {
		backupHooks.spoolFileCopying = nil
		backupHooks.spoolFileCopied = nil
		backupHooks.archiveWritten = nil
	})

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a record that grows while it is copied stops the backup")
	assert.Contains(t, err.Error(), "grew")
	assert.Equal(t, []string{"event-1.json"}, copying, "the record was not copied at all")
	assert.Empty(t, copied, "the record was copied before the backup refused it")
	assert.False(t, written, "the archive was written before the backup refused it")
	assert.NoFileExists(t, archive, "the backup published an archive it could not hold")
}

// The content that is counted cannot overflow: the size of a file is
// compared with what is left of the bound before it is added, so a size that
// does not fit is refused and never counted.
func TestTheContentThatIsCountedCannotOverflow(t *testing.T) {
	limit := &sizeLimit{what: "the archive that is written"}
	require.NoError(t, limit.add(maxEntrySize, "a file of the bound of a file"))

	err := limit.add(math.MaxInt64, "a size that does not fit")
	require.Error(t, err, "a size that cannot be counted is refused")
	assert.Equal(t, maxEntrySize, limit.total, "the refused size was counted")
}
