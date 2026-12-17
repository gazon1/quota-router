package deploymentbackup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The archive of a deployment holds files: the manifest, the database of the
// controller and the files of the spool of the gateway. Every other kind of
// TAR entry — a link, a directory, a special file — is refused instead of
// being skipped: an entry that is skipped is an entry the manifest does not
// describe and the restore does not write, and the archive would be read in
// one way by the check and in another by the restore.

// writeArchiveWithEntry writes an archive that holds the manifest, the
// database of the controller and one entry of the given type.
func writeArchiveWithEntry(t *testing.T, path string, header tar.Header) {
	t.Helper()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)

	body := []byte("the database of the controller")
	manifest := &Manifest{
		BackupID:  "backup-1",
		CreatedAt: "2026-12-16T00:00:00Z",
		Files:     []FileEntry{entry(ControllerPath, body)},
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(raw))}))
	_, err = tw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: ControllerPath, Mode: 0o600, Size: int64(len(body))}))
	_, err = tw.Write(body)
	require.NoError(t, err)

	require.NoError(t, tw.WriteHeader(&header))
	if header.Size > 0 {
		_, err = tw.Write([]byte("payload"))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// An entry that is not a regular file is refused by the check and by the
// restore, and both refuse it in the same way.
func TestAnArchiveWithAnEntryThatIsNotAFileIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header tar.Header
		wants  string
	}{
		{
			name:   "a symbolic link",
			header: tar.Header{Name: SpoolPath + "/event-1.json", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777},
			wants:  "symbolic link",
		},
		{
			name:   "a hard link",
			header: tar.Header{Name: SpoolPath + "/event-2.json", Typeflag: tar.TypeLink, Linkname: ControllerPath, Mode: 0o600},
			wants:  "hard link",
		},
		{
			name:   "a directory",
			header: tar.Header{Name: SpoolPath + "/nested", Typeflag: tar.TypeDir, Mode: 0o755},
			wants:  "directory",
		},
		{
			name:   "a named pipe",
			header: tar.Header{Name: SpoolPath + "/event-3.json", Typeflag: tar.TypeFifo, Mode: 0o600},
			wants:  "named pipe",
		},
		{
			name:   "a character device",
			header: tar.Header{Name: SpoolPath + "/event-4.json", Typeflag: tar.TypeChar, Mode: 0o600},
			wants:  "character device",
		},
		{
			name:   "an unknown type",
			header: tar.Header{Name: SpoolPath + "/event-5.json", Typeflag: 'X', Mode: 0o600},
			wants:  "not a regular file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archive := filepath.Join(dir, "deployment.tar.gz")
			writeArchiveWithEntry(t, archive, tc.header)

			_, err := Verify(archive)
			require.Error(t, err, "an archive with %s in it is not an archive of a deployment", tc.name)
			assert.Contains(t, err.Error(), tc.wants, "the failure does not name the kind of the entry")

			// The restore reads the archive with the same rule: it refuses
			// the same archive, and it writes nothing.
			out := filepath.Join(dir, "restore")
			_, err = Restore(archive, out)
			require.Error(t, err, "a restore of an archive with %s in it is not a restore", tc.name)
			assert.Contains(t, err.Error(), tc.wants)
			_, err = os.Stat(out)
			assert.Error(t, err, "the restore published something it refused to read")
		})
	}
}

// The path of an entry is checked as well: an entry that names a path out of
// the archive is refused before it is written anywhere.
func TestAnArchiveWithAnEntryThatNamesAPathOutOfTheArchiveIsRefused(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "deployment.tar.gz")
	writeArchiveWithEntry(t, archive, tar.Header{Name: "../escape.json", Mode: 0o600, Size: 7})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with a path out of it is not an archive of a deployment")
	assert.Contains(t, err.Error(), "unusable path")

	out := filepath.Join(dir, "restore")
	_, err = Restore(archive, out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unusable path")
}

// The spool of the gateway is flat: its records are files of the directory
// and the tool of the gateway reads them the same way. A directory inside the
// spool is a structure nobody described, and the backup does not skip it: it
// stops, because a directory that were skipped would take its content out of
// the archive without a word about it.
func TestABackupRefusesASpoolThatHoldsADirectory(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	nested := filepath.Join(spool, "nested")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "event-2.json"), []byte("{}"), 0o600))

	archive := filepath.Join(dir, "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool with a directory in it is not a spool a backup can take")
	assert.Contains(t, err.Error(), "directory", "the failure does not name the reason")

	_, err = os.Stat(archive)
	require.Error(t, err, "the backup published an archive of a spool it could not take")
}

// The records of the spool that are not records of the gateway are kept as
// they are, and the directory that is not part of the format is the one
// thing the backup refuses.
func TestABackupKeepsTheMarkersOfTheSpoolAndRefusesOnlyTheDirectory(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	spool := filepath.Join(dir, "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "status.json"), []byte("{}"), 0o600))

	archive := filepath.Join(dir, "deployment.tar.gz")
	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)
	paths := make([]string, 0, len(manifest.Files))
	for _, f := range manifest.Files {
		paths = append(paths, f.Path)
	}
	assert.Contains(t, paths, SpoolPath+"/event-1.json")
	assert.Contains(t, paths, SpoolPath+"/status.json", "a marker of the gateway is kept")
}
