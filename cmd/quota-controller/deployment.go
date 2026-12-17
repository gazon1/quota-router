package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/gazon1/quota-router/internal/deploymentbackup"
)

// deploymentCmd implements `quota-controller backup-deployment`,
// `quota-controller verify-deployment-backup` and
// `quota-controller restore-deployment`.
//
// The three subcommands are the Go half of the procedure of
// deploy/backup-deployment.sh and deploy/restore-deployment.sh: the script
// moves the files of the two stores out of their volumes, and the binary
// takes them into one archive, checks it and writes it back out.
//
//	quota-controller backup-deployment --controller-db <db> --spool <dir> --out <archive>
//	quota-controller verify-deployment-backup <archive>
//	quota-controller verify-deployment-backup --spool-presence <archive>
//	quota-controller restore-deployment --archive <archive> --out <dir>
func deploymentCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: quota-controller backup-deployment | verify-deployment-backup | restore-deployment")
		return 2
	}
	switch args[0] {
	case "backup-deployment":
		return backupDeployment(args[1:], stdout, stderr)
	case "verify-deployment-backup":
		return verifyDeploymentBackup(args[1:], stdout, stderr)
	case "restore-deployment":
		return restoreDeployment(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown deployment command %q\n", args[0])
		return 2
	}
}

// backupDeployment takes the archive of the deployment.
func backupDeployment(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup-deployment", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts deploymentbackup.Options
	fs.StringVar(&opts.ControllerDB, "controller-db", "", "path of the controller database snapshot")
	fs.StringVar(&opts.SpoolDir, "spool", "", "path of the usage spool of the gateway")
	fs.StringVar(&opts.SpoolRecords, "spool-records", "", "path of the listing of the spool records")
	fs.StringVar(&opts.Archive, "out", "", "path of the archive to write")
	fs.StringVar(&opts.ControllerRevision, "controller-revision", "", "revision of the controller")
	fs.StringVar(&opts.BifrostImage, "bifrost-image", "", "image of the gateway")
	fs.StringVar(&opts.BifrostDigest, "bifrost-digest", "", "digest of the image of the gateway")
	fs.StringVar(&opts.ConfigRevision, "config-revision", "", "revision of the configuration")
	fs.StringVar(&opts.BackupID, "backup-id", "", "identity of the backup")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: quota-controller backup-deployment --controller-db <db> --out <archive>")
		return 2
	}
	manifest, err := deploymentbackup.Create(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(stderr, "the backup failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "backup %s: controller revision %s, schema version %d, gateway %s, %d file(s), gateway spool %s, spool %s\n",
		manifest.BackupID, manifest.Controller.Revision, manifest.Controller.SchemaVersion,
		manifest.Bifrost.Digest, len(manifest.Files), spoolPresence(manifest), spoolCounts(manifest))
	// The files of the spool that are not records are kept by the backup, and
	// the operator is told about them: they are the markers of the state of
	// the gateway, and a file that nobody expected is better named than
	// silently carried.
	if extra := manifest.SpoolFilesThatAreNotRecords(); len(extra) > 0 {
		fmt.Fprintf(stdout, "the archive keeps %d file(s) of the spool that are not records: %s\n",
			len(extra), strings.Join(extra, ", "))
	}
	return 0
}

// verifyDeploymentBackup checks an archive that already exists.
func verifyDeploymentBackup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify-deployment-backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	// The presence of the spool of the gateway is a fact about the archive
	// that the procedure of the restore has to know before it touches the
	// live stores. The manifest is read here, by the code that knows the
	// rule, and the answer is given as a single word: the caller does not
	// read the manifest itself, so the two of them cannot disagree about
	// what the archive holds.
	spoolOnly := fs.Bool("spool-presence", false, "print only whether the archive carries the usage spool of the gateway")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: quota-controller verify-deployment-backup <archive>")
		return 2
	}
	manifest, err := deploymentbackup.Verify(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	// A backup of a newer controller is not readable by this build, so it is
	// refused here and not at the start of the restored deployment.
	if err := deploymentbackup.CheckSchema(manifest.Controller.SchemaVersion); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if *spoolOnly {
		fmt.Fprintln(stdout, spoolPresence(manifest))
		return 0
	}
	fmt.Fprintf(stdout, "backup %s: taken %s, controller revision %s, schema version %d, gateway %s, %d file(s), gateway spool %s, spool %s\n",
		manifest.BackupID, manifest.CreatedAt, manifest.Controller.Revision, manifest.Controller.SchemaVersion,
		manifest.Bifrost.Digest, len(manifest.Files), spoolPresence(manifest), spoolCounts(manifest))
	return 0
}

// restoreDeployment writes the content of an archive into a new directory.
func restoreDeployment(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("restore-deployment", flag.ContinueOnError)
	fs.SetOutput(stderr)
	archive := fs.String("archive", "", "path of the archive")
	out := fs.String("out", "", "path of the new directory of the restore")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: quota-controller restore-deployment --archive <archive> --out <dir>")
		return 2
	}
	manifest, err := deploymentbackup.Restore(*archive, *out)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if err := deploymentbackup.CheckSchema(manifest.Controller.SchemaVersion); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "restored %s into %s: controller revision %s, schema version %d, gateway spool %s, spool %s\n",
		manifest.BackupID, *out, manifest.Controller.Revision, manifest.Controller.SchemaVersion, spoolPresence(manifest), spoolCounts(manifest))
	return 0
}

// spoolPresence renders the presence of the spool of the gateway in a
// stable way, so a reader of the output sees the same line every time.
//
// The presence of the spool is a fact of its own: a deployment with a
// gateway whose spool holds no record and a deployment without a gateway
// look the same in the files of an archive, and the operator has to be told
// which one the archive was taken from.
func spoolPresence(manifest *deploymentbackup.Manifest) string {
	if manifest.HasSpool() {
		return "yes"
	}
	return "no"
}

// spoolCounts renders the counts of the records of the spool in a stable
// order, so a reader of the output sees the same line every time.
func spoolCounts(manifest *deploymentbackup.Manifest) string {
	kinds := make([]string, 0, len(manifest.Spool))
	for kind := range manifest.Spool {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	out := ""
	for _, kind := range kinds {
		if out != "" {
			out += ", "
		}
		out += fmt.Sprintf("%s=%d", kind, manifest.Spool[kind])
	}
	if out == "" {
		return "empty"
	}
	return out
}
