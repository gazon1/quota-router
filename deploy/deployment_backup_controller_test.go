package deploy

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/gazon1/quota-router/internal/deploymentbackup"
	"github.com/gazon1/quota-router/internal/store"
)

// The controller of the deployment of the test is the controller of this
// repository.
//
// The scripts of the procedure of the deployment talk to the controller
// binary, and the controller binary is the only reader of the manifest of
// an archive: the shell asks it whether the archive carries the spool of the
// gateway and it answers with the rule of the code that reads the manifest.
// The tests of the deployment therefore run the same code: the binary of the
// tests is run again with controllerOfTestEnv in its environment, and it
// then answers the commands of the deployment with the code of the
// repository.
//
// A stand-in that read the manifest with a rule of its own would be a second
// reader of the manifest, and the two readers could disagree about the same
// archive: the shell would answer that an archive carries a spool that the
// controller refuses to read, and the procedure would publish a restore of
// an archive it does not understand.
const controllerOfTestEnv = "QUOTA_ROUTER_TEST_CONTROLLER"

// TestMain runs the tests of the deployment and, when the binary is run
// again as the controller of the deployment of the test, the commands of
// the controller.
func TestMain(m *testing.M) {
	if os.Getenv(controllerOfTestEnv) == "1" {
		os.Exit(controllerOfTest(os.Args[1:]))
	}
	// The database of the controller of the deployment of the test is
	// created once for the tests: it is a real database, because the
	// controller of the deployment takes a snapshot of it with VACUUM INTO,
	// and every deployment of the test starts with a copy of it.
	path, content, err := liveDatabase()
	if err != nil {
		fmt.Fprintf(os.Stderr, "the deployment of the test has no database: %v\n", err)
		os.Exit(1)
	}
	liveDatabasePath = path
	liveDB = content
	code := m.Run()
	os.RemoveAll(filepath.Dir(path))
	os.Exit(code)
}

// controllerBinary is the binary of the tests of the deployment. It is the
// controller of the deployment of the test when it is run with the
// environment of the controller.
func controllerBinary() string {
	path, err := filepath.Abs(os.Args[0])
	if err != nil {
		return os.Args[0]
	}
	return path
}

// liveDatabase creates the database of the controller of the deployment of
// the test and returns the file of it and its content.
//
// The database is a real SQLite database: the controller of the deployment
// takes a snapshot of it with VACUUM INTO, and a file that is not a database
// cannot be snapshotted. It is created once for the tests of the deployment
// and copied into the volume of every deployment of the test, so that every
// deployment of the test starts with the same database and the content of
// the two stores can be told apart.
func liveDatabase() (string, string, error) {
	dir, err := os.MkdirTemp("", "quota-router-deploy-")
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "quota-router.db")
	st, err := store.Open(store.Config{Path: path}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return "", "", err
	}
	if err := st.Migrate(context.Background()); err != nil {
		st.Close()
		return "", "", err
	}
	if err := st.Close(); err != nil {
		return "", "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	return path, string(raw), nil
}

// controllerOfTest answers the commands of the deployment with the code of
// the repository.
//
// The commands are the ones of the controller binary of the deployment:
// the archive of the deployment is taken, checked and read by them, and the
// answers they give are the answers of the procedure of the restore.
func controllerOfTest(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: quota-controller backup-deployment | verify-deployment-backup | restore-deployment")
		return 2
	}
	switch args[0] {
	case "verify-deployment-backup":
		return verifyDeploymentBackupOfTest(args[1:])
	case "backup-deployment":
		return backupDeploymentOfTest(args[1:])
	case "restore-deployment":
		return restoreDeploymentOfTest(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown deployment command %q\n", args[0])
		return 2
	}
}

// verifyDeploymentBackupOfTest checks an archive that already exists and
// answers the question of the procedure of the restore: does the archive
// carry the usage spool of the gateway?
//
// The answer is one word, and the rule behind it is the rule of the code
// that reads the manifest: the caller does not read the manifest itself.
func verifyDeploymentBackupOfTest(args []string) int {
	fs := flag.NewFlagSet("verify-deployment-backup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	spoolOnly := fs.Bool("spool-presence", false, "print only whether the archive carries the usage spool of the gateway")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: quota-controller verify-deployment-backup <archive>")
		return 2
	}
	manifest, err := deploymentbackup.Verify(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if err := deploymentbackup.CheckSchema(manifest.Controller.SchemaVersion); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if *spoolOnly {
		if manifest.HasSpool() {
			fmt.Println("yes")
		} else {
			fmt.Println("no")
		}
		return 0
	}
	fmt.Printf("backup %s: taken %s, controller revision %s, schema version %d, %d file(s)\n",
		manifest.BackupID, manifest.CreatedAt, manifest.Controller.Revision,
		manifest.Controller.SchemaVersion, len(manifest.Files))
	return 0
}

// backupDeploymentOfTest takes the archive of the deployment.
//
// The manifest of the archive is written by the code of the repository: the
// version of the manifest, the presence of the spool and the counts of the
// records of the spool are the rule of the one place that writes them.
func backupDeploymentOfTest(args []string) int {
	fs := flag.NewFlagSet("backup-deployment", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var opts deploymentbackup.Options
	fs.StringVar(&opts.ControllerDB, "controller-db", "", "path of the controller database snapshot")
	fs.StringVar(&opts.SpoolDir, "spool", "", "path of the usage spool of the gateway")
	fs.StringVar(&opts.Archive, "out", "", "path of the archive to write")
	fs.StringVar(&opts.ControllerRevision, "controller-revision", "", "revision of the controller")
	fs.StringVar(&opts.BifrostImage, "bifrost-image", "", "image of the gateway")
	fs.StringVar(&opts.BifrostDigest, "bifrost-digest", "", "digest of the image of the gateway")
	fs.StringVar(&opts.ConfigRevision, "config-revision", "", "revision of the configuration")
	fs.StringVar(&opts.BackupID, "backup-id", "", "identity of the backup")
	// The listing of the records of the spool is the authority of the
	// gateway on the records it holds. The stand-in of the gateway cannot
	// name the kinds of the records the way the gateway does, and a stand-in
	// that guessed them would make the counts of the manifest a guess. The
	// counts are therefore taken from the names of the files, and the
	// agreement of the listing with the files is proved by the tests of the
	// binary.
	var spoolRecords string
	fs.StringVar(&spoolRecords, "spool-records", "", "the listing of the records of the spool")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: quota-controller backup-deployment --controller-db <db> --out <archive>")
		return 2
	}
	manifest, err := deploymentbackup.Create(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "the backup failed: %v\n", err)
		return 1
	}
	fmt.Printf("backup %s: %d file(s)\n", manifest.BackupID, len(manifest.Files))
	return 0
}

// restoreDeploymentOfTest writes the content of an archive into a new
// directory.
//
// The archive is checked before it is written out, and the content that
// lands on the disk is the content that was checked against the manifest.
func restoreDeploymentOfTest(args []string) int {
	fs := flag.NewFlagSet("restore-deployment", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	archive := fs.String("archive", "", "path of the archive")
	out := fs.String("out", "", "path of the new directory of the restore")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: quota-controller restore-deployment --archive <archive> --out <dir>")
		return 2
	}
	manifest, err := deploymentbackup.Restore(*archive, *out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if err := deploymentbackup.CheckSchema(manifest.Controller.SchemaVersion); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	fmt.Printf("restored %s into %s\n", manifest.BackupID, *out)
	return 0
}
