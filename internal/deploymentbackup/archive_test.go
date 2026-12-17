package deploymentbackup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

// migratedDB creates a migrated database of the controller and returns its
// path.
func migratedDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quota-router.db")
	st, err := store.Open(store.Config{Path: path}, slog.Default())
	require.NoError(t, err)
	require.NoError(t, st.Migrate(context.Background()))
	require.NoError(t, st.Close())
	return path
}

// A deployment without a gateway has no spool: the archive carries the
// database alone and says so.
func TestADeploymentWithoutAGatewayHasNoSpool(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{
		ControllerDB: db,
		Archive:      archive,
		BackupID:     "backup-1",
		Now:          func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) },
	})
	require.NoError(t, err)
	assert.Equal(t, "backup-1", manifest.BackupID)
	assert.Equal(t, "2026-12-15T12:00:00Z", manifest.CreatedAt)
	assert.Len(t, manifest.Files, 1, "the database and nothing else")
	assert.Equal(t, ControllerPath, manifest.Files[0].Path)
	assert.Empty(t, manifest.Spool, "no spool, no records")

	verified, err := Verify(archive)
	require.NoError(t, err)
	assert.Equal(t, manifest.Files, verified.Files)
}

// A backup of a controller that is newer than this build is refused: this
// build cannot open it.
func TestABackupOfANewerControllerIsRefused(t *testing.T) {
	supported, err := store.SupportedSchemaVersion()
	require.NoError(t, err)
	assert.NoError(t, CheckSchema(supported), "the schema of this build is readable")
	assert.NoError(t, CheckSchema(supported-1), "an older schema is migrated forward")
	require.Error(t, CheckSchema(supported+1), "a newer schema is refused")
}

// A file of the archive that the manifest does not name is refused, and the
// archive is not restored.
func TestAnArchiveWithAnUnknownFileIsRefused(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err)

	// The archive is rewritten with one file the manifest does not name.
	unknown := filepath.Join(t.TempDir(), "unknown.tar.gz")
	writeArchiveWith(t, unknown, []string{"controller/extra.db"})

	_, err = Verify(unknown)
	require.Error(t, err, "an archive with an unknown file is refused")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(unknown, out)
	require.Error(t, err, "an archive with an unknown file is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote nothing")
}

// writeArchiveWith writes an archive whose manifest names no file and that
// carries the named files anyway: the shape of an archive that does not
// describe itself.
func writeArchiveWith(t *testing.T, path string, files []string) {
	t.Helper()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	no := false
	raw, err := json.Marshal(&Manifest{ManifestVersion: CurrentManifestVersion, BackupID: "backup-1",
		CreatedAt: "2026-12-16T00:00:00Z", SpoolPresent: &no})
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(raw))}))
	_, err = tw.Write(raw)
	require.NoError(t, err)
	for _, name := range files {
		body := []byte("{}")
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}))
		_, err = tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// archiveFile is one file of an archive under test.
type archiveFile struct {
	// name is the path of the file inside the archive.
	name string
	// body is the content of the file.
	body []byte
}

// entry describes one file of an archive for the manifest under test.
func entry(name string, body []byte) FileEntry {
	sum := sha256.Sum256(body)
	return FileEntry{Path: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

// writeArchive writes an archive with the given manifest and files. A
// manifest count of zero means the archive carries no manifest, and a count
// of two means it carries two of them.
func writeArchiveOf(t *testing.T, path string, manifest *Manifest, manifests int, files []archiveFile) {
	t.Helper()
	if manifest != nil && manifest.CreatedAt == "" {
		// The manifest of a backup carries the moment it was taken. The
		// fixtures below are about another rule, so they carry a moment of
		// their own and the rule is proved by its own test.
		manifest.CreatedAt = "2026-12-16T00:00:00Z"
	}
	if manifest != nil {
		// The fixtures below are about another rule, so they carry the shape
		// of a manifest of this build: the version of the manifest and the
		// explicit presence of the spool. The fixtures of the version itself
		// are written with writeArchiveWithRawManifest.
		if manifest.ManifestVersion == 0 {
			manifest.ManifestVersion = CurrentManifestVersion
		}
		if manifest.SpoolPresent == nil {
			present := false
			for _, f := range files {
				if strings.HasPrefix(f.name, SpoolPath+"/") {
					present = true
				}
			}
			manifest.SpoolPresent = &present
		}
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for i := 0; i < manifests; i++ {
		raw, err := json.Marshal(manifest)
		require.NoError(t, err)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(raw))}))
		_, err = tw.Write(raw)
		require.NoError(t, err)
	}
	for _, f := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.body))}))
		_, err := tw.Write(f.body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// An archive that carries no database of the controller is not a backup of the
// deployment, however well it agrees with itself: there is nothing in it to
// restore the accounting from.
func TestAnArchiveWithoutTheDatabaseOfTheControllerIsRefused(t *testing.T) {
	record := []byte("{}")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(SpoolPath+"/event-1.json", record),
	}}, 1, []archiveFile{{SpoolPath + "/event-1.json", record}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive without the database of the controller is refused")
	assert.Contains(t, err.Error(), ControllerPath)

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "an archive without the database of the controller is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote nothing")
}

// A manifest that names no file at all describes nothing: the archive it
// belongs to cannot be restored.
func TestAnArchiveWithAnEmptyManifestIsRefused(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1"}, 1, nil)

	_, err := Verify(archive)
	require.Error(t, err, "an archive with an empty manifest is refused")
}

// writeArchiveWithRawManifest writes an archive whose manifest is the given
// text. The rule under test is about the text of the manifest, so the
// fixture carries the text and not a manifest that the code builds.
func writeArchiveWithRawManifest(t *testing.T, path, manifest string, files []archiveFile) {
	t.Helper()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(manifest))}))
	_, err = tw.Write([]byte(manifest))
	require.NoError(t, err)
	for _, f := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.body))}))
		_, err := tw.Write(f.body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// A manifest that carries a key twice describes two manifests at once: the
// reader that sees the first value and the reader that sees the second one
// disagree about what the archive holds. The standard decoder keeps the last
// value and says nothing about the conflict, so the conflict is refused
// here: a backup that may be read in two ways cannot be restored in one way
// only.
func TestAManifestThatCarriesAKeyTwiceIsRefused(t *testing.T) {
	db := []byte("the database")
	sum := sha256.Sum256(db)
	files, err := json.Marshal([]FileEntry{{
		Path:   ControllerPath,
		Size:   int64(len(db)),
		SHA256: hex.EncodeToString(sum[:]),
	}})
	require.NoError(t, err)
	manifest := `{"manifest_version":2,"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",` +
		`"controller":{"revision":"r","schema_version":1},` +
		`"files":` + string(files) + `,` +
		`"spool_present":true,"spool_present":false}`

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveWithRawManifest(t, archive, manifest, []archiveFile{{ControllerPath, db}})

	_, err = Verify(archive)
	require.Error(t, err, "a manifest that carries a key twice is refused")
	assert.Contains(t, err.Error(), "ambiguous")
	assert.Contains(t, err.Error(), "spool_present")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "the ambiguous archive is not restored")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote nothing")
}

// A key that is carried twice in a nested object is refused as well: the
// ambiguity of the manifest is not only in its top level.
func TestAManifestThatCarriesAKeyTwiceInAnObjectIsRefused(t *testing.T) {
	db := []byte("the database")
	sum := sha256.Sum256(db)
	files, err := json.Marshal([]FileEntry{{
		Path:   ControllerPath,
		Size:   int64(len(db)),
		SHA256: hex.EncodeToString(sum[:]),
	}})
	require.NoError(t, err)
	manifest := `{"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",` +
		`"controller":{"revision":"r","revision":"other","schema_version":1},` +
		`"files":` + string(files) + `}`

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveWithRawManifest(t, archive, manifest, []archiveFile{{ControllerPath, db}})

	_, err = Verify(archive)
	require.Error(t, err, "a manifest that carries a key twice in an object is refused")
	assert.Contains(t, err.Error(), "ambiguous")
	assert.Contains(t, err.Error(), "revision")
}

// A manifest that carries every key once is read as it is: the refusal of
// the ambiguity does not refuse the ordinary archive.
func TestAManifestThatCarriesEveryKeyOnceIsAccepted(t *testing.T) {
	db := []byte("the database")
	sum := sha256.Sum256(db)
	files, err := json.Marshal([]FileEntry{{
		Path:   ControllerPath,
		Size:   int64(len(db)),
		SHA256: hex.EncodeToString(sum[:]),
	}})
	require.NoError(t, err)
	manifest := `{"manifest_version":2,"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",` +
		`"controller":{"revision":"r","schema_version":1},` +
		`"bifrost":{"image":"i","digest":"d"},"config":{"revision":"c"},` +
		`"files":` + string(files) + `,"spool":{},"spool_present":false}`

	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveWithRawManifest(t, archive, manifest, []archiveFile{{ControllerPath, db}})

	verified, err := Verify(archive)
	require.NoError(t, err, "an ordinary manifest is read")
	assert.Equal(t, "backup-1", verified.BackupID)
}

// A manifest that names a path twice describes two archives at once, and the
// restore of it would be a guess.
func TestAManifestThatNamesAPathTwiceIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
		entry(ControllerPath, db),
	}}, 1, []archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest that names a path twice is refused")
	assert.Contains(t, err.Error(), "twice")
}

// A file the manifest names and the archive does not hold is a missing file.
func TestAnArchiveWithAMissingFileIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
		entry(SpoolPath+"/event-1.json", []byte("{}")),
	}}, 1, []archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with a missing file is refused")
	assert.Contains(t, err.Error(), "incomplete")
}

// A file of the archive that the manifest does not name is refused as well:
// the restore of it would publish something nobody described.
func TestAnArchiveWithAnExtraFileIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, 1, []archiveFile{{ControllerPath, db}, {ControllerPath + ".wal", []byte("the log")}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with a file nobody named is refused")
}

// The size of a file is part of the description of the archive: a file of
// another size is not the file the manifest names.
func TestAnArchiveWithAWrongSizeIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	wrong := entry(ControllerPath, db)
	wrong.Size++
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{wrong}}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with a file of another size is refused")
	assert.Contains(t, err.Error(), "bytes")
}

// The checksum of a file is part of the description of the archive: a file of
// another content is not the file the manifest names.
func TestAnArchiveWithAWrongChecksumIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	wrong := entry(ControllerPath, db)
	wrong.SHA256 = strings.Repeat("0", 64)
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{wrong}}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with a file of another content is refused")
	assert.Contains(t, err.Error(), "checksum")
}

// A checksum that is not a checksum cannot be checked against a file: the
// manifest is refused before the files are read.
func TestAManifestWithAnUnusableChecksumIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	wrong := entry(ControllerPath, db)
	wrong.SHA256 = "not a checksum"
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{wrong}}, 1,
		[]archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest with an unusable checksum is refused")
}

// A path that leaves the directory of the restore is refused: the archive
// would write outside of it.
func TestAManifestWithAnUnsafePathIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
		entry("../escape", []byte("{}")),
	}}, 1, []archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "a manifest with an unsafe path is refused")
}

// An archive without a manifest says nothing about itself: it is not a
// backup.
func TestAnArchiveWithoutAManifestIsRefused(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, nil, 0, []archiveFile{{ControllerPath, []byte("the database")}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive without a manifest is refused")
}

// An archive that carries the same file twice cannot be read in one way
// only: the restore of it would be a guess.
func TestAnArchiveThatCarriesTheSameFileTwiceIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, 1, []archiveFile{{ControllerPath, db}, {ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive that carries a file twice is refused")
	assert.Contains(t, err.Error(), "twice")
}

// An archive that carries two manifests describes two backups at once.
func TestAnArchiveWithTwoManifestsIsRefused(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, 2, []archiveFile{{ControllerPath, db}})

	_, err := Verify(archive)
	require.Error(t, err, "an archive with two manifests is refused")
}

// A restore of a backup this build cannot read must not leave a staged
// restore behind: the schema is checked before a file is written.
func TestARestoreOfANewerSchemaWritesNothing(t *testing.T) {
	supported, err := store.SupportedSchemaVersion()
	require.NoError(t, err)
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{
		BackupID:   "backup-1",
		Controller: ControllerInfo{SchemaVersion: supported + 1},
		Files:      []FileEntry{entry(ControllerPath, db)},
	}, 1, []archiveFile{{ControllerPath, db}})

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.Error(t, err, "a restore of a newer schema is refused")
	_, err = os.Stat(out)
	require.Error(t, err, "the refused restore wrote nothing")
}

// A deployment without a gateway has no spool, and the archive of one is
// complete without it: the absence of the spool is not an absence of a
// backup.
func TestAnArchiveWithoutTheSpoolIsComplete(t *testing.T) {
	db := []byte("the database")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	writeArchiveOf(t, archive, &Manifest{BackupID: "backup-1", Files: []FileEntry{
		entry(ControllerPath, db),
	}}, 1, []archiveFile{{ControllerPath, db}})

	manifest, err := Verify(archive)
	require.NoError(t, err)
	assert.Len(t, manifest.Files, 1, "the database and nothing else")
}

// The listing of the gateway's own tool is the authority on the records of
// the spool: the manifest counts the records the gateway counted, not the
// records a file name looks like. The listing has to name every record of
// the spool: a listing that names less cannot describe the spool, and a
// backup that keeps it would publish counts of a guess.
func TestTheListingOfTheSpoolRecordsIsTheAuthorityOnTheCounts(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-2.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "dead-1.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "resv-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte(
		`[{"name":"event-1.json","kind":"pending"},{"name":"event-2.json","kind":"pending"},`+
			`{"name":"dead-1.json","kind":"dead"},{"name":"resv-1.json","kind":"reservation"}]`), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"pending": 2, "dead": 1, "reservation": 1}, manifest.Spool,
		"the counts of the manifest are the counts of the gateway")

	verified, err := Verify(archive)
	require.NoError(t, err)
	assert.Equal(t, manifest.Spool, verified.Spool)
}

// An empty listing is an answer and not a failure: the spool holds no
// record, and the manifest says so instead of counting the names of the
// files.
func TestAnEmptyListingOfTheSpoolRecordsMeansNoRecords(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	// A file of the spool that is not a record: the state of the gateway is
	// kept by the backup, and it is not a record of the usage events.
	require.NoError(t, os.WriteFile(filepath.Join(spool, "status.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte("[]"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	manifest, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.NoError(t, err)
	assert.Empty(t, manifest.Spool, "the listing of the gateway says that the spool holds no record")
}

// A listing that was named and cannot be read is an error of the backup:
// the counts of the manifest would be a guess of the file names, and an
// archive that describes its records by a guess is not a recovery point.
func TestABackupRefusesAListingOfTheSpoolRecordsItCannotRead(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: filepath.Join(t.TempDir(), "there-is-no-listing.json"),
		Archive:      archive,
	})
	require.Error(t, err, "a listing that cannot be read stops the backup")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A listing that cannot be decoded is refused the same way: the backup does
// not fall back on a guess.
func TestABackupRefusesAListingOfTheSpoolRecordsItCannotDecode(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte("{not a listing"), 0o600))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		SpoolRecords: listing,
		Archive:      archive,
	})
	require.Error(t, err, "a listing that cannot be decoded stops the backup")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A record of the spool that cannot be read is an error of the backup and
// not a record the backup drops: a backup that loses an undelivered event
// is not a recovery point.
func TestABackupRefusesASpoolRecordItCannotRead(t *testing.T) {
	db := migratedDB(t)
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "event-1.json"), []byte("{}"), 0o600))
	// A record whose name leads nowhere: the backup cannot measure it and
	// cannot copy it either.
	require.NoError(t, os.Symlink("there-is-no-such-record", filepath.Join(spool, "event-2.json")))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	_, err := Create(context.Background(), Options{
		ControllerDB: db,
		SpoolDir:     spool,
		Archive:      archive,
	})
	require.Error(t, err, "a record of the spool that cannot be read stops the backup")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// The checksum of a file that cannot be read is an error and not an empty
// string: an empty checksum would be a manifest entry that no file of the
// archive can ever match.
func TestTheChecksumOfAFileThatCannotBeReadIsAnError(t *testing.T) {
	digest, err := fileDigest(filepath.Join(t.TempDir(), "there-is-no-such-file"))
	require.Error(t, err, "a file that cannot be read has no checksum")
	assert.Empty(t, digest)
}

// A restore never writes over a directory that is already there: the
// directory of somebody else keeps its content, and the restore refuses the
// name.
func TestARestoreRefusesADestinationThatIsAlreadyThere(t *testing.T) {
	db := migratedDB(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	_, err := Create(context.Background(), Options{ControllerDB: db, Archive: archive})
	require.NoError(t, err)

	// A destination that holds something: the content is the content of
	// somebody else and the restore leaves it alone.
	out := filepath.Join(t.TempDir(), "staged")
	require.NoError(t, os.MkdirAll(out, 0o700))
	other := filepath.Join(out, "the-file-of-another-process")
	require.NoError(t, os.WriteFile(other, []byte("not ours"), 0o600))

	_, err = Restore(archive, out)
	require.Error(t, err, "a restore does not write over a directory that is already there")
	raw, err := os.ReadFile(other)
	require.NoError(t, err, "the restore deleted the content of another process")
	assert.Equal(t, "not ours", string(raw))

	// An empty destination is refused as well: it is a name somebody else
	// took, and a restore that takes it over would replace it.
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.MkdirAll(empty, 0o700))
	_, err = Restore(archive, empty)
	require.Error(t, err, "a restore does not take a directory that is already there")
	assert.DirExists(t, empty, "the refused restore removed the directory")
}

// The publication of the staged directory is one atomic step that replaces
// nothing: a destination that is taken between the check of the name and the
// publication is refused, and the content of the other process is left
// alone.
//
// The race itself cannot be staged from the outside, because it happens
// inside the publication, so the step that decides it is proved here.
func TestThePublicationOfARestoreReplacesNothing(t *testing.T) {
	parent := t.TempDir()
	tmp := filepath.Join(parent, ".staged")
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "the-staged-file"), []byte("the staged file"), 0o600))
	out := filepath.Join(parent, "staged")
	require.NoError(t, os.MkdirAll(out, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(out, "the-file-of-another-process"), []byte("not ours"), 0o600))

	err := publishDir(tmp, out)
	require.Error(t, err, "the publication took a destination that was taken")
	raw, err := os.ReadFile(filepath.Join(out, "the-file-of-another-process"))
	require.NoError(t, err, "the publication deleted the content of another process")
	assert.Equal(t, "not ours", string(raw))
	assert.NoFileExists(t, filepath.Join(out, "the-staged-file"),
		"the publication wrote into a directory of another process")

	// A free name is published with its whole content.
	free := filepath.Join(parent, "free")
	require.NoError(t, publishDir(tmp, free))
	raw, err = os.ReadFile(filepath.Join(free, "the-staged-file"))
	require.NoError(t, err, "the publication did not write the staged content")
	assert.Equal(t, "the staged file", string(raw))
}
