package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

// newBackupDB creates a migrated database and returns its path.
func newBackupDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quota-router.db")
	st, err := store.Open(store.Config{Path: path}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)
	require.NoError(t, st.Migrate(context.Background()))
	require.NoError(t, st.Close())
	return path
}

// TestBackupWritesAVerifiedSnapshot covers the operator path: the backup
// command writes a file and says that it is usable.
func TestBackupWritesAVerifiedSnapshot(t *testing.T) {
	db := newBackupDB(t)
	target := filepath.Join(t.TempDir(), "backup.db")

	var out, errOut bytes.Buffer
	code := backupCmd([]string{"backup", "--path", db, target}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Contains(t, out.String(), "integrity ok")
	assert.FileExists(t, target)

	// The snapshot is self-contained: no sidecar is needed to read it.
	entries, err := os.ReadDir(filepath.Dir(target))
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, e.Name(), "-wal")
		assert.NotContains(t, e.Name(), "-shm")
	}
}

// TestBackupRefusesAnExistingTarget keeps a backup from replacing a previous
// one: the operator would lose the earlier restore point.
func TestBackupRefusesAnExistingTarget(t *testing.T) {
	db := newBackupDB(t)
	target := filepath.Join(t.TempDir(), "backup.db")
	require.NoError(t, os.WriteFile(target, []byte("existing"), 0o600))

	var out, errOut bytes.Buffer
	code := backupCmd([]string{"backup", "--path", db, target}, &out, &errOut)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut.String(), "already exists")
}

// TestVerifyBackupRejectsABrokenFile makes sure the verification is not a
// rubber stamp: a file that is not a database is refused.
func TestVerifyBackupRejectsABrokenFile(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken.db")
	require.NoError(t, os.WriteFile(broken, []byte("not a database"), 0o600))

	var out, errOut bytes.Buffer
	code := backupCmd([]string{"verify-backup", broken}, &out, &errOut)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut.String(), "broken.db")
}

// TestVerifyBackupReportsTheSchemaVersion is the check an operator compares
// against the running controller before a restore.
func TestVerifyBackupReportsTheSchemaVersion(t *testing.T) {
	db := newBackupDB(t)
	target := filepath.Join(t.TempDir(), "backup.db")
	var out, errOut bytes.Buffer
	require.Equal(t, 0, backupCmd([]string{"backup", "--path", db, target}, &out, &errOut))

	out.Reset()
	errOut.Reset()
	require.Equal(t, 0, backupCmd([]string{"verify-backup", target}, &out, &errOut), "stderr: %s", errOut.String())
	assert.True(t, strings.Contains(out.String(), "schema version"), "output: %s", out.String())
}
