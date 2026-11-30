package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// BackupInfo describes a backup file that was opened and checked.
type BackupInfo struct {
	// Path is the file that was checked.
	Path string
	// Version is the schema version the file carries: the highest applied
	// migration. Zero means the file holds no migration history and is not a
	// controller database.
	Version int64
	// Integrity is the result of SQLite's integrity check. It is "ok" for a
	// usable file.
	Integrity string
	// Size is the file size in bytes.
	Size int64
}

// VerifyBackup opens a backup file read-only and checks that it is usable:
// the file opens as a SQLite database, the integrity check passes, and the
// schema version is readable.
//
// The check is read-only on purpose. A backup is the operator's recovery
// path, so verifying it must not modify it, and a verification that needed
// write access could not be trusted on a file that is already damaged.
//
// The file is opened read-only, so no "-wal" or "-shm" sidecar is created
// next to it and the file keeps the bytes the backup published.
func VerifyBackup(ctx context.Context, path string) (BackupInfo, error) {
	info := BackupInfo{Path: path}
	st, err := os.Stat(path)
	if err != nil {
		return info, fmt.Errorf("verify backup %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return info, fmt.Errorf("verify backup %s: not a regular file", path)
	}
	info.Size = st.Size()

	db, err := sql.Open("sqlite", "file:"+escapePath(filepath.ToSlash(path))+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return info, fmt.Errorf("verify backup %s: %w", path, classify(err))
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return info, fmt.Errorf("verify backup %s: %w", path, classify(err))
	}
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&info.Integrity); err != nil {
		return info, fmt.Errorf("verify backup %s: integrity check failed: %w", path, classify(err))
	}
	if info.Integrity != "ok" {
		return info, fmt.Errorf("verify backup %s: integrity check reported %q", path, info.Integrity)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1").Scan(&info.Version); err != nil {
		return info, fmt.Errorf("verify backup %s: schema version unreadable: %w", path, classify(err))
	}
	return info, nil
}

// Backup writes a consistent copy of the database to path using VACUUM INTO.
//
// A plain file copy of a WAL database is not a backup: rows still in "-wal" are
// missed, and copying while the controller writes yields a torn image.
// VACUUM INTO resolves the WAL inside SQLite, holds a read transaction for
// consistency, and writes one self-contained file with no "-wal"/"-shm"
// sidecars. Restore is: stop the controller, replace the database with the
// backup, remove any stale "-wal"/"-shm", start.
//
// VACUUM INTO refuses to overwrite, so an existing target is an error rather
// than a silent replacement. The snapshot goes to a private temporary file in
// the same directory and is published under the target name with a hard link,
// which cannot clobber: of two concurrent backups with one target, one wins and
// the loser removes only its own temporary file.
func (s *Store) Backup(ctx context.Context, path string) error {
	if path == "" {
		return errors.New("backup: path must not be empty")
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("backup: %s already exists", path)
	}

	// VACUUM INTO creates its file with the process umask, and a Chmod only after
	// it finished would leave the snapshot readable while it is being written.
	// Giving SQLite a path inside a private directory protects it for the whole
	// write, without touching the process-wide umask.
	tmpDir, err := os.MkdirTemp(filepath.Dir(path), ".backup-*")
	if err != nil {
		return fmt.Errorf("backup to %s: %w", path, err)
	}
	defer os.RemoveAll(tmpDir)
	tmpPath := filepath.Join(tmpDir, "snapshot.db")

	// The path is interpolated into SQL, and SQLite string literals escape a
	// single quote by doubling it.
	_, err = s.db.ExecContext(ctx, "VACUUM INTO '"+sqlQuote(tmpPath)+"'")
	if err != nil {
		return fmt.Errorf("backup to %s: %w", path, classify(err))
	}
	// VACUUM INTO creates the file with the process umask (0644 under 0022) and
	// a backup holds the same rows as the database, so restore the owner-only
	// mode before it is published under its real name.
	if err := os.Chmod(tmpPath, dbPerm); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("backup to %s: %w", path, err)
	}
	// os.Rename would overwrite a target that appeared meanwhile, so publish with a
	// hard link instead: it fails with EEXIST, which is the contract callers
	// asked for — a new file, never a silent replacement.
	if err := os.Link(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("backup: %s already exists", path)
		}
		return fmt.Errorf("backup to %s: %w", path, err)
	}
	// The link is the published backup; the temporary name is now one more link
	// to the same inode and can go.
	return os.Remove(tmpPath)
}

func sqlQuote(v string) string {
	out := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		if v[i] == '\'' {
			out = append(out, '\'')
		}
		out = append(out, v[i])
	}
	return string(out)
}
