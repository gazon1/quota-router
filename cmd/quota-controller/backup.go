package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/store"
)

// backupCmd implements `quota-controller backup` and
// `quota-controller verify-backup`.
//
// The two subcommands exist so the operator's backup procedure does not depend
// on a sqlite3 CLI: the controller image ships no such tool, and a backup that
// cannot be taken is not a procedure. Both work on the same database the
// daemon uses.
//
//	quota-controller backup [--path <db>] <target>
//	quota-controller verify-backup <file>
//
// The backup is taken with VACUUM INTO, so it is consistent while the
// controller keeps running and the file is self-contained: no "-wal" or "-shm"
// sidecar is needed to restore it.
func backupCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: quota-controller backup [--path <db>] <target> | verify-backup <file>")
		return 2
	}
	switch args[0] {
	case "backup":
		return backupFile(args[1:], stdout, stderr)
	case "verify-backup":
		return verifyBackupFile(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown backup command %q\n", args[0])
		return 2
	}
}

// backupFile takes the snapshot and verifies the file it produced.
func backupFile(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("path", "", "path to the database file (default: the configured SQLite path)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: quota-controller backup [--path <db>] <target>")
		return 2
	}
	target := fs.Arg(0)

	path := *dbPath
	if path == "" {
		cfg, err := config.Load()
		if err != nil {
			// A configuration that does not load is exactly the case where an
			// operator still wants a backup, so the message names the flag
			// that works around it instead of giving up.
			fmt.Fprintf(stderr, "cannot read the configured database path: %v\n"+
				"pass --path <db> to name the database file explicitly\n", err)
			return 1
		}
		path = cfg.SQLite.Path
	}
	if _, err := os.Stat(path); err != nil {
		fmt.Fprintf(stderr, "database %s is not readable: %v\n", path, err)
		return 1
	}

	st, err := store.Open(store.Config{Path: path}, nil)
	if err != nil {
		fmt.Fprintf(stderr, "open database %s: %v\n", path, err)
		return 1
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.Backup(ctx, target); err != nil {
		fmt.Fprintf(stderr, "backup failed: %v\n", err)
		return 1
	}
	info, err := store.VerifyBackup(ctx, target)
	if err != nil {
		fmt.Fprintf(stderr, "backup written to %s but verification failed: %v\n", target, err)
		return 1
	}
	fmt.Fprintf(stdout, "backup %s: %d bytes, schema version %d, integrity %s\n",
		target, info.Size, info.Version, info.Integrity)
	return 0
}

// verifyBackupFile checks a backup file that already exists — the copy on the
// host, or the file that was just restored into the volume.
func verifyBackupFile(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify-backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: quota-controller verify-backup <file>")
		return 2
	}
	info, err := store.VerifyBackup(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "backup %s: %d bytes, schema version %d, integrity %s\n",
		info.Path, info.Size, info.Version, info.Integrity)
	return 0
}
