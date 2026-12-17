package deploymentbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

// snapshotsIn lists the snapshots that a failed backup left behind in the
// directory of the archive.
func snapshotsIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	leftovers := []string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".controller-snapshot-") {
			leftovers = append(leftovers, entry.Name())
		}
	}
	return leftovers
}

// A snapshot that the backup could not take is not left behind: the
// deployment whose backups keep failing does not fill the disk of the
// operator with the leftovers of its own failures (issue #266).
func TestASnapshotThatCouldNotBeTakenIsNotLeftBehind(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "deployment.tar.gz")

	// The database cannot be opened: the file is not a database.
	broken := filepath.Join(t.TempDir(), "broken.db")
	require.NoError(t, os.WriteFile(broken, []byte("not a database"), 0o600))
	_, err := snapshot(context.Background(), broken, archive)
	require.Error(t, err, "a database that cannot be opened has no snapshot")
	assert.Empty(t, snapshotsIn(t, dir), "the failed snapshot was left behind")

	// The snapshot itself fails: the context is already cancelled.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = snapshot(cancelled, db, archive)
	require.Error(t, err, "a snapshot that could not be taken has no snapshot")
	assert.Empty(t, snapshotsIn(t, dir), "the failed snapshot was left behind")
}

// The one case in which a snapshot is really left behind is a backup that
// failed after the store published the file: the file is on the disk and the
// backup did not happen. The snapshot owns the file until it is complete, so
// the file is removed with the failure of the backup.
func TestASnapshotOfAFailedBackupIsRemovedWithTheFailure(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "deployment.tar.gz")

	previous := takeSnapshot
	t.Cleanup(func() { takeSnapshot = previous })
	takeSnapshot = func(ctx context.Context, dbPath, name string) error {
		// The store published the snapshot, and the backup failed anyway.
		require.NoError(t, os.WriteFile(name, []byte("the snapshot"), 0o600))
		return errors.New("the backup failed")
	}

	_, err := snapshot(context.Background(), db, archive)
	require.Error(t, err, "the failed backup has no snapshot")
	assert.Contains(t, err.Error(), "the backup failed",
		"the failure of the backup is hidden")
	assert.Empty(t, snapshotsIn(t, dir), "the snapshot of the failed backup was left behind")
}

// A snapshot that is complete belongs to the caller: it is the file the
// archive is written from, and the caller removes it when it is done.
func TestASnapshotThatIsCompleteBelongsToTheCaller(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "deployment.tar.gz")

	file, err := snapshot(context.Background(), db, archive)
	require.NoError(t, err, "the snapshot of a healthy database is taken")
	require.NotEmpty(t, file, "the snapshot names no file")

	info, err := store.VerifyBackup(context.Background(), file)
	require.NoError(t, err, "the snapshot is not a usable database")
	assert.Greater(t, info.Size, int64(0), "the snapshot holds nothing")
	assert.Len(t, snapshotsIn(t, dir), 1, "the snapshot of the caller is not there")

	// The caller owns the file and removes it: the backup removes the
	// snapshot it took when it is done with it.
	require.NoError(t, os.Remove(file))
	assert.Empty(t, snapshotsIn(t, dir), "the snapshot of the caller was left behind")
}

// A failure of the removal does not hide the failure of the backup: the
// reason of the backup is the reason of the error.
func TestAFailureOfTheRemovalDoesNotHideTheFailureOfTheBackup(t *testing.T) {
	db := migratedDB(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "deployment.tar.gz")

	previous := takeSnapshot
	t.Cleanup(func() { takeSnapshot = previous })
	takeSnapshot = func(ctx context.Context, dbPath, name string) error {
		// The file is published by the store, and the directory of the
		// archive is made unwritable, so the removal of the snapshot fails.
		require.NoError(t, os.WriteFile(name, []byte("the snapshot"), 0o600))
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		return errors.New("the backup failed")
	}

	_, err := snapshot(context.Background(), db, archive)
	require.Error(t, err, "the failed backup has no snapshot")
	assert.Contains(t, err.Error(), "the backup failed",
		"the failure of the removal hides the failure of the backup")
}
