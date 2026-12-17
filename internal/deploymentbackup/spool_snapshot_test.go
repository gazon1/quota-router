package deploymentbackup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spoolWithRecords makes a spool of the gateway with the given records.
func spoolWithRecords(t *testing.T, records map[string]string) string {
	t.Helper()
	spool := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(spool, 0o700))
	for name, body := range records {
		require.NoError(t, os.WriteFile(filepath.Join(spool, name), []byte(body), 0o600))
	}
	return spool
}

// A record that disappears while the spool is copied is not in the archive,
// and an archive of a spool that is not the spool of the deployment is not a
// recovery point: the backup refuses it (issue #266).
func TestABackupRefusesARecordThatDisappearedWhileTheSpoolWasCopied(t *testing.T) {
	db := migratedDB(t)
	spool := spoolWithRecords(t, map[string]string{"event-1.json": "{}"})
	record := filepath.Join(spool, "event-1.json")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	backupHooks.spoolFileCopied = func(name string) {
		require.NoError(t, os.Remove(record))
	}
	t.Cleanup(func() { backupHooks.spoolFileCopied = nil })

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool that changed under the backup is archived")
	assert.Contains(t, err.Error(), "disappeared", "the failure does not name the reason")
	assert.NoFileExists(t, archive, "the backup published an archive of a spool that changed under it")
}

// A record that appears while the spool is copied is not in the archive
// either, and the backup refuses it: the directory of the spool is not the
// one the archive describes (issue #266).
func TestABackupRefusesARecordThatAppearedWhileTheSpoolWasCopied(t *testing.T) {
	db := migratedDB(t)
	spool := spoolWithRecords(t, map[string]string{"event-1.json": "{}"})
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	backupHooks.spoolFileCopied = func(name string) {
		require.NoError(t, os.WriteFile(filepath.Join(spool, "event-2.json"), []byte("{}"), 0o600))
	}
	t.Cleanup(func() { backupHooks.spoolFileCopied = nil })

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a spool that changed under the backup is archived")
	assert.Contains(t, err.Error(), "appeared", "the failure does not name the reason")
	assert.NoFileExists(t, archive, "the backup published an archive of a spool that changed under it")
}

// A record that is truncated while it is copied is refused: the copy of a
// part of a record is not a record, and the backup does not archive a file
// that changed under it.
func TestABackupRefusesARecordThatShrankWhileItWasCopied(t *testing.T) {
	db := migratedDB(t)
	spool := spoolWithRecords(t, map[string]string{"event-1.json": "0123456789"})
	record := filepath.Join(spool, "event-1.json")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	backupHooks.spoolFileCopying = func(name string) {
		require.NoError(t, os.Truncate(record, 3))
	}
	t.Cleanup(func() { backupHooks.spoolFileCopying = nil })

	_, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.Error(t, err, "a record that changed under the backup is archived")
	assert.Contains(t, err.Error(), "shrank", "the failure does not name the reason")
	assert.NoFileExists(t, archive, "the backup published an archive of a spool that changed under it")
}

// The archive holds the record as it was copied: a record whose content was
// changed under the backup after it was copied does not change what the
// archive holds, and the manifest describes what the archive holds.
//
// This is the limit of the check of the spool: the copy of a file proves
// that the file did not change while it was read, and it says nothing about
// what happened to it afterwards. The boundary of the backup is the one of
// the caller, which stops the writers of the deployment for the duration of
// the backup (deploy/backup-deployment.sh).
func TestTheArchiveHoldsTheRecordAsItWasCopied(t *testing.T) {
	db := migratedDB(t)
	spool := spoolWithRecords(t, map[string]string{"event-1.json": "the record of the spool"})
	record := filepath.Join(spool, "event-1.json")
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	backupHooks.spoolFileCopied = func(name string) {
		require.NoError(t, os.WriteFile(record, []byte("another content"), 0o600))
	}
	t.Cleanup(func() { backupHooks.spoolFileCopied = nil })

	manifest, err := Create(context.Background(), Options{ControllerDB: db, SpoolDir: spool, Archive: archive})
	require.NoError(t, err, "the backup of a stable spool is refused")

	described, ok := manifestEntry(manifest, SpoolPath+"/event-1.json")
	require.True(t, ok, "the archive does not hold the record of the spool")
	assert.Equal(t, int64(len("the record of the spool")), described.Size,
		"the manifest describes another content than the one the archive holds")

	out := filepath.Join(t.TempDir(), "staged")
	_, err = Restore(archive, out)
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(SpoolPath), "event-1.json"))
	require.NoError(t, err)
	assert.Equal(t, "the record of the spool", string(content),
		"the archive holds the content of the file after the copy")
}
