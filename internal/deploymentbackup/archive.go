// Package deploymentbackup takes and verifies a backup of the managed
// deployment: the controller's database and the gateway's usage spool.
//
// The two stores have different responsibilities and one writer each, so a
// backup of one of them restores an installation whose accounting and whose
// undelivered events no longer describe the same history. This package takes
// both into one archive, describes it with a manifest, checks it before it is
// published and restores it into a new place, never over the live one.
//
// The archive holds no secret and no payload: the controller's database and
// the spool of usage records are the whole of it. The manifest names the
// revisions of the deployment, the files of the archive with their checksums
// and the records of the spool by kind.
package deploymentbackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/store"
)

const (
	// ManifestName is the file of the manifest inside the archive.
	ManifestName = "manifest.json"
	// ControllerPath is the path of the controller's database inside the
	// archive.
	ControllerPath = "controller/quota-router.db"
	// SpoolPath is the path of the usage spool inside the archive.
	SpoolPath = "bifrost/usage-outbox"
)

// CurrentManifestVersion is the version of the manifest this build writes.
//
// The version names the shape of the manifest, so that a reader never has to
// guess it: a versioned manifest carries the explicit presence of the spool,
// and the files of the archive never decide it. An archive without a version
// was made by an older controller, and it is refused with a message that
// names the reason instead of being read with a rule of its own (issue
// #265).
const CurrentManifestVersion = 2

// The bounds of the content of an archive.
//
// The archive of a deployment holds a database and the records of a spool.
// A file of many gigabytes is not one of them, and an archive that declares
// one is refused before its content is read: a header that announces more
// than the archive can hold is either a mistake or an attempt to make the
// reader of the archive write more to the disk than the archive says.
//
// The bounds are generous on purpose. They are the size of a deployment and
// not the size of a test: a restore that cannot read the backup of a real
// deployment is not a restore, and a limit that no deployment ever reaches
// costs nothing.
//
// The bounds are one rule, and the archive that is written and the archive
// that is read both go through it: a backup that is written is a backup that
// can be read, and a bound that is applied in one place only is a bound that
// the other place can break.
//
// The bounds are variables and not constants so that the tests of the
// package can lower them and prove the rules themselves without writing a
// file of many gigabytes. The values are the ones of a deployment.
var (
	// maxEntrySize is the size of the largest file of an archive.
	maxEntrySize int64 = 4 << 30
	// maxTotalSize is the size of the whole content of an archive, once it
	// is uncompressed.
	maxTotalSize int64 = 16 << 30
	// maxManifestSize is the size of the manifest of an archive.
	maxManifestSize int64 = 1 << 20
)

// sizeLimit counts the content of an archive against the bounds of a backup
// of the deployment.
//
// The limit is used while the archive is written and while it is read, and
// it holds the content that was counted so far: the content of a file is
// counted once, and the content of the whole archive is counted as the files
// are added to it.
type sizeLimit struct {
	// what names the content that is counted, so that a refusal says what
	// did not fit.
	what string
	// total is the content that was counted so far.
	total int64
}

// checkFileSize refuses a size of one file that a backup of the deployment
// does not hold.
//
// The size is checked before the file is copied or read, so that a file
// that cannot be part of a backup costs nothing.
func checkFileSize(size int64, what string) error {
	if size < 0 {
		return fmt.Errorf("%s has a negative size", what)
	}
	if size > maxEntrySize {
		return fmt.Errorf("%s has %d bytes: a backup of the deployment holds no file of that size", what, size)
	}
	return nil
}

// checkManifestSize refuses a manifest that is larger than the manifest of a
// backup of the deployment may be.
func checkManifestSize(size int64, what string) error {
	if size > maxManifestSize {
		return fmt.Errorf("%s is larger than the manifest of a backup of the deployment may be", what)
	}
	return nil
}

// fits reports whether a file of the given size still fits in the bound of
// the whole content.
//
// The size of the file is compared with what is left of the bound of the
// whole content and the sum is made after the comparison, so that the sum
// of the sizes cannot overflow.
func (l *sizeLimit) fits(size int64, what string) error {
	// The content that was counted is at most the bound of the whole
	// content and the size of the file is compared with what is left of it,
	// so that the sum of the two cannot overflow.
	if size > maxTotalSize-l.total {
		return fmt.Errorf("%s holds more content than a backup of the deployment may hold", l.what)
	}
	return checkFileSize(size, what)
}

// add counts the size of a file against the bound of the whole content.
func (l *sizeLimit) add(size int64, what string) error {
	if err := l.fits(size, what); err != nil {
		return err
	}
	l.total += size
	return nil
}

// Manifest describes one backup of the deployment.
//
// It carries the identity of the deployment the backup was taken from, the
// identity of the backup itself and the content of the archive. It carries no
// secret and no request payload: the revision of a deployment and the
// checksum of a file say nothing about the traffic that went through it.
type Manifest struct {
	// ManifestVersion is the version of the shape of the manifest. It is
	// additive: it describes the manifest and it holds no fact of the
	// deployment.
	ManifestVersion int `json:"manifest_version,omitempty"`
	// BackupID identifies the backup. It is unique per backup and is the
	// name the archive is published under.
	BackupID string `json:"backup_id"`
	// CreatedAt is when the backup was taken, in UTC.
	CreatedAt string `json:"created_at"`
	// Controller describes the controller the backup was taken from.
	Controller ControllerInfo `json:"controller"`
	// Bifrost describes the gateway the backup was taken from.
	Bifrost BifrostInfo `json:"bifrost"`
	// Config describes the configuration the deployment ran with.
	Config ConfigInfo `json:"config"`
	// Files lists every file of the archive with its size and its checksum.
	Files []FileEntry `json:"files"`
	// Spool counts the records of the usage spool by kind.
	Spool map[string]int `json:"spool"`
	// SpoolPresent says whether the deployment the backup was taken from had
	// a gateway, and therefore a usage spool.
	//
	// The manifest of the current version has to carry the field: an archive
	// that does not say whether the deployment had a gateway is refused, and
	// it is never read with a rule of its own. The field is a pointer so that
	// the absence of it is told apart from a false: a spool that holds
	// nothing and a deployment that has no gateway at all look the same in
	// the files of an archive, and a restore that cannot tell them apart
	// either drops the records that arrived after the backup or publishes a
	// spool into a deployment that has no gateway (issue #265).
	SpoolPresent *bool `json:"spool_present,omitempty"`
}

// HasSpool reports whether the archive carries the usage spool of the
// gateway.
//
// The answer is the explicit field of the manifest: the manifest of a
// versioned archive says whether the deployment had a gateway, and the files
// of the archive never decide it. The files of the archive and the shell
// that reads them are the two readers of the old rule, and they are the two
// that drifted apart before (issue #265).
func (m *Manifest) HasSpool() bool {
	if m == nil || m.SpoolPresent == nil {
		return false
	}
	return *m.SpoolPresent
}

// ControllerInfo describes the controller of the deployment.
type ControllerInfo struct {
	// Revision is the revision of the controller: the commit it was built
	// from, or the tag of the image.
	Revision string `json:"revision"`
	// SchemaVersion is the schema version of the database of the backup. A
	// restore of an older schema is migrated forward on the next start.
	SchemaVersion int64 `json:"schema_version"`
}

// BifrostInfo describes the gateway of the deployment.
type BifrostInfo struct {
	// Image is the image of the gateway.
	Image string `json:"image"`
	// Digest is the digest of the image. The tag names the release and the
	// digest names the bytes: the record format of the spool belongs to the
	// gateway, so the operator is told when the gateway of the backup is
	// another one than the gateway of the deployment.
	Digest string `json:"digest"`
}

// ConfigInfo describes the configuration of the deployment.
type ConfigInfo struct {
	// Revision identifies the configuration. It is a checksum of the
	// configuration files, never the files themselves: a configuration file
	// carries the keys of the providers.
	Revision string `json:"revision"`
}

// FileEntry describes one file of the archive.
type FileEntry struct {
	// Path is the path of the file inside the archive.
	Path string `json:"path"`
	// Size is the size of the file in bytes.
	Size int64 `json:"size"`
	// SHA256 is the checksum of the content of the file.
	SHA256 string `json:"sha256"`
}

// SpoolFilesThatAreNotRecords returns the files of the spool of the archive
// that are not records of the usage events: the markers of the state of the
// gateway and the state file itself.
//
// The backup keeps every file of the spool, and the operator is told about
// the ones the gateway does not count as records: they are evidence of the
// state of the gateway, and a file that nobody expected is better named than
// silently carried.
func (m *Manifest) SpoolFilesThatAreNotRecords() []string {
	if m == nil {
		return nil
	}
	var names []string
	for _, f := range m.Files {
		if !strings.HasPrefix(f.Path, SpoolPath+"/") {
			continue
		}
		if isRecordKind(spoolKind(strings.TrimPrefix(f.Path, SpoolPath+"/"))) {
			continue
		}
		names = append(names, strings.TrimPrefix(f.Path, SpoolPath+"/"))
	}
	sort.Strings(names)
	return names
}

// Options describes the backup to take.
type Options struct {
	// ControllerDB is the path of the controller's database snapshot. It is
	// checked before it is archived: a file that is not a usable database is
	// not a recovery point.
	ControllerDB string
	// SpoolDir is the path of the usage spool of the gateway. An empty path
	// means a deployment without a spool, and the archive carries none.
	SpoolDir string
	// SpoolRecords is the path of the listing of the spool records, as the
	// gateway's own outbox-admin tool writes it. It is optional: without it
	// the counts of the manifest are taken from the names of the files.
	SpoolRecords string
	// Archive is the path of the archive to write. An existing file is never
	// replaced: a recovery point that can be replaced by accident is not a
	// recovery point.
	Archive string
	// ControllerRevision is the revision of the controller.
	ControllerRevision string
	// BifrostImage and BifrostDigest identify the gateway.
	BifrostImage  string
	BifrostDigest string
	// ConfigRevision identifies the configuration.
	ConfigRevision string
	// BackupID identifies the backup. It is derived from the moment when it
	// is empty.
	BackupID string
	// Now is the clock of the backup. It is a field so a test can say when
	// the backup was taken.
	Now func() time.Time
}

// Create takes the backup and writes the archive.
//
// The archive is written under its own name and never replaces an existing
// one. The manifest is written first, so a truncated archive is refused by
// the verification instead of being read as a complete one.
func Create(ctx context.Context, opts Options) (*Manifest, error) {
	if opts.ControllerDB == "" {
		return nil, errors.New("the controller database is not named")
	}
	if opts.Archive == "" {
		return nil, errors.New("the archive is not named")
	}
	now := time.Now().UTC
	if opts.Now != nil {
		now = opts.Now
	}
	created := now().UTC()

	// The snapshot is taken with the controller's own mechanism (VACUUM
	// INTO), so the archive holds a consistent copy of the database even
	// when the source is live and its last pages are still in the
	// write-ahead log. A plain copy of a live database would be a copy of
	// a moment that never existed.
	snapshot, err := snapshot(ctx, opts.ControllerDB, opts.Archive)
	if err != nil {
		return nil, err
	}
	defer os.Remove(snapshot)

	// The snapshot is checked before it is archived: a file that SQLite
	// cannot open, or whose integrity check fails, is not a recovery point,
	// and an archive that carries it would only carry the failure further.
	info, err := store.VerifyBackup(ctx, snapshot)
	if err != nil {
		return nil, fmt.Errorf("the controller database is not a usable backup: %w", err)
	}

	// The bounds of the content of an archive are applied while the archive
	// is written and not only when it is read: a database or a spool that
	// cannot be part of a backup of the deployment is refused before it is
	// copied and before the archive is written, and the disk of the operator
	// does not hold a copy of it for nothing. The bounds are the ones of the
	// reading of an archive, and they are one rule.
	limit := &sizeLimit{what: "the archive that is written"}
	if err := limit.add(info.Size, "the database of the controller"); err != nil {
		return nil, err
	}

	// The files of the spool are copied into a directory of their own before
	// they are archived, and the archive is written from the copies. A file
	// of the spool may be replaced between the reading of it and the writing
	// of it, and an archive that holds another content than the one the
	// manifest describes is not a recovery point.
	copyDir := ""
	if opts.SpoolDir != "" {
		copyDir, err = os.MkdirTemp(filepath.Dir(opts.Archive), ".spool-copy-*")
		if err != nil {
			return nil, fmt.Errorf("create the directory of the copies of the spool: %w", err)
		}
		defer os.RemoveAll(copyDir)
	}
	spool, err := spoolFiles(opts.SpoolDir, copyDir, limit)
	if err != nil {
		return nil, err
	}

	backupID := opts.BackupID
	if backupID == "" {
		backupID = created.Format("20060102-150405")
	}
	// The presence of the spool is written down, even when the spool holds
	// nothing: a deployment with a gateway and an empty spool is not a
	// deployment without a gateway, and a restore has to be able to tell
	// them apart.
	spoolPresent := opts.SpoolDir != ""
	manifest := &Manifest{
		ManifestVersion: CurrentManifestVersion,
		BackupID:        backupID,
		CreatedAt:       created.Format(time.RFC3339),
		Controller: ControllerInfo{
			Revision:      opts.ControllerRevision,
			SchemaVersion: info.Version,
		},
		Bifrost:      BifrostInfo{Image: opts.BifrostImage, Digest: opts.BifrostDigest},
		Config:       ConfigInfo{Revision: opts.ConfigRevision},
		Files:        []FileEntry{},
		Spool:        map[string]int{},
		SpoolPresent: &spoolPresent,
	}
	controllerDigest, err := fileDigest(snapshot)
	if err != nil {
		return nil, fmt.Errorf("read the checksum of the database of the controller: %w", err)
	}
	manifest.Files = append(manifest.Files, FileEntry{
		Path:   ControllerPath,
		Size:   info.Size,
		SHA256: controllerDigest,
	})
	for _, f := range spool {
		manifest.Files = append(manifest.Files, FileEntry{Path: f.archivePath, Size: f.size, SHA256: f.digest})
		manifest.Spool[f.kind]++
	}
	if opts.SpoolRecords != "" {
		// The listing of the gateway's own tool is the authority on the
		// records of the spool: it knows which files are records and which
		// are a marker of the state. A listing that was named and cannot
		// be read is an error of the backup and not a reason to fall back
		// on a guess of the file names: an archive that describes its
		// records by a guess is not a recovery point. An empty listing is
		// an answer too: it means that the spool holds no record.
		records, err := spoolListing(opts.SpoolRecords)
		if err != nil {
			return nil, fmt.Errorf("read the listing of the records of the spool %s: %w", opts.SpoolRecords, err)
		}
		counts, err := checkSpoolAgainstListing(records, spool)
		if err != nil {
			return nil, err
		}
		manifest.Spool = counts
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })

	if err := writeArchive(opts.Archive, manifest, snapshot, spool); err != nil {
		return nil, err
	}
	if backupHooks.archiveWritten != nil {
		backupHooks.archiveWritten(opts.Archive)
	}
	// The archive is checked before it is published: a backup that cannot be
	// verified is not a recovery point, and an archive that was written
	// wrong would be restored by an operator who believes it is good.
	if _, err := Verify(opts.Archive); err != nil {
		os.Remove(opts.Archive)
		return nil, fmt.Errorf("the archive that was written cannot be verified: %w", err)
	}
	return manifest, nil
}

// snapshot takes a consistent copy of the controller's database next to the
// archive. The copy is taken with VACUUM INTO, the mechanism the controller
// already uses for its own backups, so the copy holds every committed page of
// the database and none of the pages of a transaction that did not commit.
//
// The snapshot owns the file it names until it is complete. The file is
// removed when anything goes wrong, and the ownership passes to the caller
// only when the snapshot is there: a backup that failed leaves no snapshot
// behind, and a deployment whose backups keep failing does not fill the disk
// of the operator with the leftovers of its own failures.
//
// A failure of the removal does not hide the failure of the backup: the
// reason of the backup is the reason of the error, and the failure of the
// removal is told beside it.
func snapshot(ctx context.Context, dbPath, archive string) (_ string, err error) {
	if _, err := os.Stat(dbPath); err != nil {
		return "", fmt.Errorf("the controller database %s is not readable: %w", dbPath, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(archive), ".controller-snapshot-*.db")
	if err != nil {
		return "", fmt.Errorf("create the snapshot of the database: %w", err)
	}
	file := tmp.Name()
	// From here on the file belongs to this function: every failure removes
	// it, and only a complete snapshot is handed to the caller.
	defer func() {
		if err == nil {
			return
		}
		if rmErr := os.Remove(file); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove the snapshot of the database %s: %w", file, rmErr))
		}
	}()
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("create the snapshot of the database: %w", err)
	}
	// VACUUM INTO writes into a file that does not exist yet.
	if err := os.Remove(file); err != nil {
		return "", fmt.Errorf("prepare the snapshot of the database: %w", err)
	}
	if err := takeSnapshot(ctx, dbPath, file); err != nil {
		return "", err
	}
	return file, nil
}

// takeSnapshot opens the database of the controller and writes the snapshot
// of it into the given path.
//
// It is a variable so that the tests can reproduce a failure of the backup
// that a caller of the package cannot see: a snapshot that is on the disk and
// a backup that failed afterwards is the one case in which a snapshot is left
// behind, and it cannot be staged from the outside.
var takeSnapshot = func(ctx context.Context, dbPath, name string) error {
	st, err := store.Open(store.Config{Path: dbPath}, slog.Default())
	if err != nil {
		return fmt.Errorf("open the database %s: %w", dbPath, err)
	}
	defer st.Close()
	if err := st.Backup(ctx, name); err != nil {
		return fmt.Errorf("snapshot the database %s: %w", dbPath, err)
	}
	return nil
}

// backupHooks are the seams of the backup. The tests use them to change
// what the backup reads while it works, which is the only way to reproduce a
// race that a caller of the package cannot see.
var backupHooks struct {
	// spoolFileOpened runs after a file of the spool has been opened and
	// before it is copied.
	spoolFileOpened func(name string)
	// spoolFileCopying runs after a file of the spool has been measured and
	// accepted and before its content is copied. The tests use it to change
	// the file under the backup, which is the only way to reproduce a file
	// that grows while it is copied.
	spoolFileCopying func(name string)
	// spoolFileCopied runs after a file of the spool has been copied and
	// before the archive is written.
	spoolFileCopied func(name string)
	// archiveWritten runs after the archive has been written and before it
	// is verified.
	archiveWritten func(path string)
}

// spoolFile is one file of the usage spool.
type spoolFile struct {
	// path is the path of the private copy of the file. The archive is
	// written from the copy and never from the file of the spool: a file
	// that is replaced between the reading of it and the writing of it would
	// put another content in the archive than the one the manifest
	// describes.
	path string
	// archivePath is the path of the file inside the archive.
	archivePath string
	// size is the size of the file in bytes.
	size int64
	// digest is the checksum of the content of the file.
	digest string
	// kind is the kind of the record the file holds.
	kind string
}

// spoolFiles lists the files of the usage spool and takes a private copy of
// each of them. Every file of the directory is taken: a reservation or a
// terminal-loss record is never discarded by a backup, and a temporary file
// of a crash is evidence as well.
func spoolFiles(dir, copyDir string, limit *sizeLimit) ([]spoolFile, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the usage spool %s: %w", dir, err)
	}
	files := make([]spoolFile, 0, len(entries))
	copied := map[string]bool{}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		// The entry is measured through its own name and not through the
		// file it may point at: a symbolic link in the spool would take the
		// content of a file outside the spool into the archive, and the
		// archive holds the data of the deployment and nothing else. A link
		// is therefore refused instead of followed, and the backup stops
		// there: a spool that holds a link is a spool whose content cannot
		// be described in one way only.
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("stat the spool record %s: %w", entry.Name(), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("the spool record %s is a symbolic link: the backup does not follow a link out of the spool", entry.Name())
		}
		if info.IsDir() {
			// The spool of the gateway is flat: its records are files of the
			// directory, and the tool of the gateway reads them the same way.
			// A directory inside the spool is therefore a structure nobody
			// described, and the backup does not skip it: a directory that
			// were skipped would take its content out of the archive, and the
			// archive would be published without it and without a word about
			// it. The backup stops instead.
			return nil, fmt.Errorf("the spool holds the directory %s: the spool of the gateway is flat, and the backup does not take a directory into the archive", entry.Name())
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("the spool record %s is not a regular file: the backup does not take it", entry.Name())
		}
		// The record is measured and copied through its own name: an entry
		// of the spool that cannot be read is an error of the backup, not a
		// record the backup may drop.
		size, digest, copyPath, err := copySpoolFile(path, entry.Name(), copyDir, limit)
		if err != nil {
			return nil, err
		}
		files = append(files, spoolFile{
			path:        copyPath,
			archivePath: SpoolPath + "/" + entry.Name(),
			size:        size,
			digest:      digest,
			kind:        spoolKind(entry.Name()),
		})
		copied[entry.Name()] = true
	}
	// The directory of the spool is read again after the copy. The copy of
	// a file proves that the file did not change under the backup, and it
	// says nothing about the directory: a record that appeared or that
	// disappeared while the spool was copied is not in the archive, and an
	// archive of a spool that is not the spool of the deployment is not a
	// recovery point. The names are compared and not the files: the files
	// are compared with the copies of them, one by one.
	//
	// The check is a check of the directory and not an atomic snapshot of
	// it: a file whose content was changed in place after it was copied
	// keeps the content it had when it was copied, and a writer that runs
	// during the backup may still write the next record of the spool after
	// the directory was read the second time. The boundary of the backup is
	// the one of the caller: the writers of the deployment are stopped for
	// the duration of the backup (deploy/backup-deployment.sh), and the
	// listing of the gateway is taken in the same boundary and compared
	// with the copies.
	after, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the usage spool %s again: %w", dir, err)
	}
	left := map[string]bool{}
	for _, entry := range after {
		left[entry.Name()] = true
	}
	for name := range copied {
		if !left[name] {
			return nil, fmt.Errorf("the spool record %s disappeared while the spool was copied: the backup does not publish an archive of a spool that changed under it", name)
		}
		delete(left, name)
	}
	for name := range left {
		return nil, fmt.Errorf("the spool record %s appeared while the spool was copied: the backup does not publish an archive of a spool that changed under it", name)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].archivePath < files[j].archivePath })
	return files, nil
}

// copySpoolFile takes a private copy of one file of the spool and returns
// its size and its checksum.
//
// The file is opened once, and the copy is made of what the open handle
// holds. The name of a file of the spool may be given to another file
// between the reading of it and the writing of it, and a backup that
// archives a file it did not measure is not a recovery point. The open file
// is therefore compared with the entry of the directory: a file that was
// replaced under the backup is refused instead of archived, and a link that
// took the place of a file is never followed.
func copySpoolFile(path, name, copyDir string, limit *sizeLimit) (int64, string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", "", fmt.Errorf("read the spool record %s: %w", name, err)
	}
	defer f.Close()
	if backupHooks.spoolFileOpened != nil {
		backupHooks.spoolFileOpened(name)
	}
	opened, err := f.Stat()
	if err != nil {
		return 0, "", "", fmt.Errorf("stat the spool record %s: %w", name, err)
	}
	if !opened.Mode().IsRegular() {
		return 0, "", "", fmt.Errorf("the spool record %s is not a regular file: the backup does not take it", name)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return 0, "", "", fmt.Errorf("stat the spool record %s: %w", name, err)
	}
	if !os.SameFile(opened, current) {
		return 0, "", "", fmt.Errorf("the spool record %s was replaced while it was read: the backup does not archive a file that changed under it", name)
	}
	// The file is measured before it is copied: a file that does not fit in
	// a backup of the deployment is refused before it is copied, and the
	// disk of the operator does not hold a copy of it for nothing.
	if err := limit.fits(opened.Size(), fmt.Sprintf("the spool record %s", name)); err != nil {
		return 0, "", "", err
	}
	if backupHooks.spoolFileCopying != nil {
		backupHooks.spoolFileCopying(name)
	}
	copyPath := filepath.Join(copyDir, name)
	out, err := os.OpenFile(copyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", "", fmt.Errorf("copy the spool record %s: %w", name, err)
	}
	h := sha256.New()
	// The copy reads at most the size that was measured and one byte more:
	// a file that grows while it is copied is refused instead of being
	// copied in part, and a copy that is not the whole of the file is not a
	// recovery point.
	size, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(f, opened.Size()+1))
	if err != nil {
		out.Close()
		os.Remove(copyPath)
		return 0, "", "", fmt.Errorf("copy the spool record %s: %w", name, err)
	}
	if size > opened.Size() {
		out.Close()
		os.Remove(copyPath)
		return 0, "", "", fmt.Errorf("the spool record %s grew while it was copied: the backup does not archive a file that changed under it", name)
	}
	if size < opened.Size() {
		// The file was smaller than it was measured: it was truncated under
		// the backup, and a copy of a part of a record is not a record. The
		// backup does not archive a file that changed under it, and the size
		// that was measured is the size that is counted.
		out.Close()
		os.Remove(copyPath)
		return 0, "", "", fmt.Errorf("the spool record %s shrank while it was copied: the backup does not archive a file that changed under it", name)
	}
	// The size that was copied is the size that is counted: the file is the
	// file that was measured, and the content of the archive is the content
	// that was copied.
	if err := limit.add(size, fmt.Sprintf("the spool record %s", name)); err != nil {
		out.Close()
		os.Remove(copyPath)
		return 0, "", "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(copyPath)
		return 0, "", "", fmt.Errorf("copy the spool record %s: %w", name, err)
	}
	if backupHooks.spoolFileCopied != nil {
		backupHooks.spoolFileCopied(name)
	}
	return size, hex.EncodeToString(h.Sum(nil)), copyPath, nil
}

// spoolKind names the kind of the record a file of the spool holds. The
// names are the ones of the gateway's spool, so a reader of the manifest
// counts the same records the gateway counts.
func spoolKind(name string) string {
	switch {
	case name == "status.json", name == "status.json.failed", name == "status.prom":
		return "status"
	case strings.HasPrefix(name, "event-"):
		return "pending"
	case strings.HasPrefix(name, "dead-"):
		return "dead"
	case strings.HasPrefix(name, "corrupt-"):
		return "corrupt"
	case strings.HasPrefix(name, "resv-"):
		return "reservation"
	case strings.HasPrefix(name, "released-"), strings.HasPrefix(name, "arm-failed-"),
		strings.HasPrefix(name, "arm-intent-"), strings.HasPrefix(name, "arm-confirmed-"),
		strings.HasPrefix(name, "commit-failed-"):
		return "marker"
	case strings.HasPrefix(name, ".tmp-"):
		return "temporary"
	default:
		return "other"
	}
}

// spoolRecord is one record of the listing of the gateway's own tool.
type spoolRecord struct {
	// Name is the name of the file of the record in the spool.
	Name string
	// Kind is the kind of the record: pending, dead, reservation or corrupt.
	Kind string
}

// spoolListing reads the listing of the gateway's own tool. The listing is a
// JSON array of records with a name and a kind.
//
// A listing that names a record without a name, or a record of a kind the
// gateway does not have, is refused: a listing that cannot be read in one way
// only cannot describe the spool in one way only either.
func spoolListing(path string) ([]spoolRecord, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var listed []struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, err
	}
	records := make([]spoolRecord, 0, len(listed))
	for _, r := range listed {
		if r.Name == "" {
			return nil, errors.New("the listing names a record without a name")
		}
		if !isRecordKind(r.Kind) {
			return nil, fmt.Errorf("the listing calls %s a %s record, which is not a kind of record of the gateway", r.Name, r.Kind)
		}
		records = append(records, spoolRecord{Name: r.Name, Kind: r.Kind})
	}
	return records, nil
}

// isRecordKind reports whether a kind is one of the kinds of the records of
// the spool. The kinds are the ones of the gateway's own tool, so the
// manifest counts the same records the gateway counts. The other files of the
// spool (the markers of the state, the state file itself, the leftovers of a
// crash) are not records: they are kept by the backup and they are not
// counted as records of the spool.
func isRecordKind(kind string) bool {
	switch kind {
	case "pending", "dead", "reservation", "corrupt":
		return true
	default:
		return false
	}
}

// checkSpoolAgainstListing compares the listing of the gateway's own tool
// with the files of the spool that are about to be archived.
//
// The two are one description of the same spool, and a backup that keeps one
// of them without the other describes something that is not there:
//
//   - a record the listing names and the spool does not hold would be lost by
//     the backup;
//   - a record the spool holds and the listing does not name is a record the
//     manifest cannot count, and the counts of the manifest would be a guess.
//
// The files that are not records are kept: a marker of the state and the
// leftovers of a crash are evidence, and the backup never throws a file of
// the spool away.
func checkSpoolAgainstListing(records []spoolRecord, files []spoolFile) (map[string]int, error) {
	archived := map[string]string{}
	for _, f := range files {
		archived[strings.TrimPrefix(f.archivePath, SpoolPath+"/")] = f.kind
	}
	listed := map[string]bool{}
	counts := map[string]int{}
	for _, r := range records {
		kind, ok := archived[r.Name]
		if !ok {
			return nil, fmt.Errorf("the record %s of the listing of the gateway is not in the spool: the backup would lose it", r.Name)
		}
		if kind != r.Kind {
			return nil, fmt.Errorf("the listing of the gateway calls %s a %s record, the name of the file says %s", r.Name, r.Kind, kind)
		}
		if listed[r.Name] {
			return nil, fmt.Errorf("the listing of the gateway names %s twice: it cannot be read in one way only", r.Name)
		}
		listed[r.Name] = true
		counts[r.Kind]++
	}
	for _, f := range files {
		name := strings.TrimPrefix(f.archivePath, SpoolPath+"/")
		if !isRecordKind(f.kind) {
			// Not a record: the file is kept in the archive and it is not
			// counted as a record of the spool.
			continue
		}
		if !listed[name] {
			return nil, fmt.Errorf("the record %s of the spool is not named by the listing of the gateway: the manifest could not count it", name)
		}
	}
	return counts, nil
}

// writeArchive writes the archive: the manifest first, then the controller's
// database and the files of the spool.
func writeArchive(target string, manifest *Manifest, controllerDB string, spool []spoolFile) error {
	// The archive is published under its own name and never replaces an
	// existing one.
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("the archive %s already exists; refusing to overwrite it", target)
		}
		return fmt.Errorf("create the archive %s: %w", target, err)
	}
	defer out.Close()

	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	fail := func(err error) error {
		tw.Close()
		gz.Close()
		out.Close()
		os.Remove(target)
		return err
	}

	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fail(err)
	}
	if err := checkManifestSize(int64(len(raw)), "the manifest of the backup"); err != nil {
		return fail(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(raw)), ModTime: createdAt()}); err != nil {
		return fail(err)
	}
	if _, err := tw.Write(raw); err != nil {
		return fail(err)
	}
	if err := writeFile(tw, ControllerPath, controllerDB); err != nil {
		return fail(err)
	}
	for _, f := range spool {
		if err := writeFile(tw, f.archivePath, f.path); err != nil {
			return fail(err)
		}
	}
	if err := tw.Close(); err != nil {
		return fail(err)
	}
	if err := gz.Close(); err != nil {
		out.Close()
		os.Remove(target)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(target)
		return err
	}
	return nil
}

// createdAt is the moment of the archive, used for the header of the
// manifest. The content of the archive carries its own moment.
func createdAt() time.Time { return time.Now().UTC() }

// writeFile writes one file of the disk into the archive.
//
// The file is measured before it is written and the content that is written
// is the content that was measured: a file that changed under the backup is
// caught by the verification of the archive, which compares the content of
// the archive with the checksum of the manifest.
func writeFile(tw *tar.Writer, name, path string) error {
	in, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if err := checkFileSize(info.Size(), fmt.Sprintf("the file %s of the backup", name)); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, in, info.Size()); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// fileDigest returns the checksum of the content of a file.
//
// A file that cannot be read is an error and not an empty checksum: an empty
// checksum would turn a read failure into a manifest entry that no file of
// the archive can ever match, and the backup would publish an archive it
// cannot restore.
func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Verify checks an archive and returns its manifest.
//
// The archive is refused when it is incomplete or corrupt: a file the
// manifest names is missing, a file of the archive carries another checksum,
// the archive carries a file the manifest does not name, or the manifest
// itself is missing or unreadable.
//
// The manifest must also describe the archive completely: it names every
// file of the archive exactly once, and it names the controller's database.
// An archive that says nothing about the database of the controller is not a
// backup of the deployment, however well it agrees with itself: there is
// nothing in it to restore the accounting from. The spool of the gateway is
// not required: a deployment without a gateway has none.
func Verify(path string) (*Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open the archive %s: %w", path, err)
	}
	defer f.Close()
	manifest, _, err := verifyArchive(f, path)
	if err != nil {
		return nil, err
	}
	if _, ok := manifestEntry(manifest, ControllerPath); !ok {
		return nil, fmt.Errorf("the archive %s is not a backup of the deployment: the manifest names no %s", path, ControllerPath)
	}
	return manifest, nil
}

// content is what the archive carries of one file: its size and its checksum.
type content struct {
	// size is the size of the file in bytes.
	size int64
	// digest is the checksum of the content of the file.
	digest string
}

// checkTarEntry refuses a TAR entry that the format of the archive does not
// hold.
//
// The archive of a deployment holds files: the manifest, the database of the
// controller and the files of the spool of the gateway. A link, a directory
// or a special file is none of them. An entry that is skipped instead of
// being refused is an entry the manifest does not describe and the restore
// does not write, and the archive would be read in one way by the check and
// in another by the restore.
//
// The check and the extraction read the archive the same way on purpose: one
// rule decides what an archive may hold, and both of them apply it.
func checkTarEntry(header *tar.Header, path string) error {
	if header.Typeflag == tar.TypeReg {
		return nil
	}
	return fmt.Errorf("the archive %s carries %s, which is not a regular file: the archive of a deployment holds files only", path, describeTarEntry(header))
}

// describeTarEntry names a TAR entry that is not a regular file in words
// that say what it is.
func describeTarEntry(header *tar.Header) string {
	switch header.Typeflag {
	case tar.TypeSymlink:
		return fmt.Sprintf("the symbolic link %s", header.Name)
	case tar.TypeLink:
		return fmt.Sprintf("the hard link %s", header.Name)
	case tar.TypeDir:
		return fmt.Sprintf("the directory %s", header.Name)
	case tar.TypeChar:
		return fmt.Sprintf("the character device %s", header.Name)
	case tar.TypeBlock:
		return fmt.Sprintf("the block device %s", header.Name)
	case tar.TypeFifo:
		return fmt.Sprintf("the named pipe %s", header.Name)
	default:
		return fmt.Sprintf("the entry %s of the type %q", header.Name, header.Typeflag)
	}
}

// checkEntrySize refuses an entry that announces more content than an archive
// of a deployment may hold.
//
// The size is read from the header of the entry, before its content is read:
// a header that announces more than the archive may hold is refused there,
// and the reader never writes more to the disk than the archive of a
// deployment may hold.
//
// The size that is counted is the one the header announces. The reader of a
// tar archive reads at most what the header announces, so the announced sizes
// are the bound of what the reader writes to the disk, and an archive that
// announces more content altogether than a backup of the deployment may hold
// is refused before the entry that would pass the bound is read.
//
// The bound is the one of the writing of an archive: the rules of the bounds
// are one rule, and the archive that is written and the archive that is read
// go through the same one.
func checkEntrySize(header *tar.Header, path string, limit *sizeLimit) error {
	return limit.add(header.Size, fmt.Sprintf("the file %s of the archive %s", header.Name, path))
}

// verifyArchive reads an archive through an open handle and checks it. It
// returns the manifest of the archive and the content of every file of it:
// its size and its checksum.
//
// The archive is read in one pass: the content of every file is measured as
// it is read and compared with the manifest when the archive has been read
// to its end. The manifest may therefore name the files before or after
// them, and a file that is named twice is refused: an archive that holds two
// files under one name cannot be read in one way only.
//
// The content of the files is what the extraction is checked against later,
// so the archive that is written out is the archive that was checked here.
func verifyArchive(f *os.File, path string) (*Manifest, map[string]content, error) {
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, fmt.Errorf("the archive %s is not readable: %w", path, err)
	}
	defer gz.Close()
	tw := tar.NewReader(gz)

	var manifest *Manifest
	manifests := 0
	seen := map[string]bool{}
	contents := map[string]content{}
	// The size of the content that was read so far. The bound of the whole
	// content is checked before a file is read, so an archive that
	// expands into more than the bound is refused before it fills the
	// disk of the operator.
	limit := &sizeLimit{what: fmt.Sprintf("the archive %s", path)}
	for {
		header, err := tw.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("the archive %s is corrupt: %w", path, err)
		}
		if err := checkTarEntry(header, path); err != nil {
			return nil, nil, err
		}
		if err := safePath(header.Name); err != nil {
			return nil, nil, fmt.Errorf("the archive %s carries an unusable path: %w", path, err)
		}
		if header.Name == ManifestName {
			raw, err := io.ReadAll(io.LimitReader(tw, maxManifestSize+1))
			if err != nil {
				return nil, nil, fmt.Errorf("read the manifest of %s: %w", path, err)
			}
			if err := checkManifestSize(int64(len(raw)), fmt.Sprintf("the manifest of %s", path)); err != nil {
				return nil, nil, err
			}
			manifests++
			if manifests > 1 {
				return nil, nil, fmt.Errorf("the archive %s carries more than one manifest: it cannot be read in one way only", path)
			}
			manifest = &Manifest{}
			if err := rejectDuplicateKeys(raw); err != nil {
				return nil, nil, fmt.Errorf("the manifest of %s is ambiguous: %w", path, err)
			}
			if err := json.Unmarshal(raw, manifest); err != nil {
				return nil, nil, fmt.Errorf("the manifest of %s is unreadable: %w", path, err)
			}
			sum := sha256.Sum256(raw)
			seen[header.Name] = true
			contents[header.Name] = content{size: int64(len(raw)), digest: hex.EncodeToString(sum[:])}
			continue
		}
		if seen[header.Name] {
			return nil, nil, fmt.Errorf("the archive %s carries %s twice: it cannot be read in one way only", path, header.Name)
		}
		if err := checkEntrySize(header, path, limit); err != nil {
			return nil, nil, err
		}
		h := sha256.New()
		size, err := io.Copy(h, tw)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s of %s: %w", header.Name, path, err)
		}
		seen[header.Name] = true
		contents[header.Name] = content{size: size, digest: hex.EncodeToString(h.Sum(nil))}
	}
	if manifest == nil {
		return nil, nil, fmt.Errorf("the archive %s carries no manifest: it is not a backup", path)
	}
	// Every file of the archive is named by the manifest, and every file of
	// the manifest is in the archive with the size and the checksum the
	// manifest says. An archive that carries a file nobody named, or that is
	// missing a file somebody named, cannot be restored in one way only.
	for name := range seen {
		if name == ManifestName {
			// The manifest describes the archive, it is not a part of it.
			continue
		}
		if _, ok := manifestEntry(manifest, name); !ok {
			return nil, nil, fmt.Errorf("the archive %s carries %s, which the manifest does not name", path, name)
		}
	}
	for _, entry := range manifest.Files {
		got, ok := contents[entry.Path]
		if !ok {
			return nil, nil, fmt.Errorf("the archive %s is incomplete: %s is missing", path, entry.Path)
		}
		if got.size != entry.Size {
			return nil, nil, fmt.Errorf("the archive %s is corrupt: %s has %d bytes, the manifest says %d", path, entry.Path, got.size, entry.Size)
		}
		if got.digest != entry.SHA256 {
			return nil, nil, fmt.Errorf("the archive %s is corrupt: %s does not match its checksum", path, entry.Path)
		}
	}
	// The manifest is checked when the archive is known to be whole: the
	// shape of the manifest is a rule about a complete archive, and the
	// completeness of the archive is the first thing to say.
	if err := validateManifest(manifest); err != nil {
		return nil, nil, fmt.Errorf("the manifest of %s is not usable: %w", path, err)
	}
	return manifest, contents, nil
}

// validateManifest checks that the manifest of an archive describes a backup
// of the deployment in one way only.
//
// The shape of the archive is part of the contract: it holds the database of
// the controller and the files of the spool of the gateway, and nothing else.
// A manifest that names a path outside of that shape describes an archive
// that is not a backup of the deployment, whatever else it says about itself.
//
// The manifest also has to carry the fields that make it a manifest: the
// identity of the backup, the moment it was taken and the schema of the
// database it holds. A manifest without them cannot be checked against
// anything.
// rejectDuplicateKeys refuses a JSON document that carries the same key
// twice in one object.
//
// The standard decoder keeps the last value of a repeated key and says
// nothing about the conflict. A manifest that carries "spool_present" twice
// with two different values can therefore be read in two ways, and a backup
// that may be read in two ways cannot be restored in one way only: the
// reader that sees the first value and the reader that sees the second one
// disagree about what the archive holds. The ambiguity is refused here, so
// that the manifest of an archive means one thing to everybody who reads it.
func rejectDuplicateKeys(raw []byte) error {
	type frame struct {
		object    bool
		keys      map[string]bool
		expectKey bool
	}
	endValue := func(stack []*frame) {
		if len(stack) == 0 {
			return
		}
		if stack[len(stack)-1].object {
			stack[len(stack)-1].expectKey = true
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the document is not valid JSON: %w", err)
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				stack = append(stack, &frame{object: true, keys: map[string]bool{}, expectKey: true})
			case '[':
				stack = append(stack, &frame{})
			case '}', ']':
				if len(stack) == 0 {
					return errors.New("the document is not valid JSON")
				}
				stack = stack[:len(stack)-1]
				endValue(stack)
			}
			continue
		}
		if len(stack) == 0 {
			return errors.New("the document is not valid JSON")
		}
		top := stack[len(stack)-1]
		if top.object && top.expectKey {
			key, ok := tok.(string)
			if !ok {
				return errors.New("the document is not valid JSON")
			}
			if top.keys[key] {
				return fmt.Errorf("the key %q is carried twice", key)
			}
			top.keys[key] = true
			top.expectKey = false
			continue
		}
		endValue(stack)
	}
	if len(stack) != 0 {
		return errors.New("the document is not valid JSON")
	}
	return nil
}

func validateManifest(manifest *Manifest) error {
	// The version of the manifest names its shape, so that the reader does
	// not have to guess it. This build speaks one shape only, the one it
	// writes, so every other version is refused with a message that names
	// the reason: a manifest of an unknown version is never read with a rule
	// of its own (issue #265).
	//
	// The reasons are kept apart, because the way out of them is not the
	// same: a manifest without a version is of an older controller, a
	// manifest of a newer version is of a newer controller, a manifest of a
	// version between the two is of a controller this build does not know,
	// and a negative version is not a version at all.
	switch {
	case manifest.ManifestVersion == 0:
		return errors.New("the manifest carries no version: the archive was made by an older controller; recreate the backup with the current controller, or upgrade the controller")
	case manifest.ManifestVersion < 0:
		return fmt.Errorf("the manifest carries the version %d, which is not a version: the archive is damaged", manifest.ManifestVersion)
	case manifest.ManifestVersion < CurrentManifestVersion:
		return fmt.Errorf("the manifest carries the version %d; this build speaks the version %d: the archive is of a controller this build does not know", manifest.ManifestVersion, CurrentManifestVersion)
	case manifest.ManifestVersion > CurrentManifestVersion:
		return fmt.Errorf("the manifest carries the version %d; this build speaks the version %d: the archive is of a newer controller", manifest.ManifestVersion, CurrentManifestVersion)
	}
	if manifest.BackupID == "" {
		return errors.New("the manifest names no backup")
	}
	if _, err := time.Parse(time.RFC3339, manifest.CreatedAt); err != nil {
		return fmt.Errorf("the manifest says the backup was taken at %q, which is not a moment", manifest.CreatedAt)
	}
	if manifest.Controller.SchemaVersion < 0 {
		return fmt.Errorf("the manifest says the database of the controller has the schema version %d", manifest.Controller.SchemaVersion)
	}
	seen := map[string]bool{}
	controllers := 0
	for _, f := range manifest.Files {
		if err := safePath(f.Path); err != nil {
			return fmt.Errorf("the manifest names an unusable path: %w", err)
		}
		if f.Path != ControllerPath && !strings.HasPrefix(f.Path, SpoolPath+"/") {
			return fmt.Errorf("the manifest names %s, which is not a part of a backup of the deployment", f.Path)
		}
		if strings.HasPrefix(f.Path, SpoolPath+"/") {
			name := strings.TrimPrefix(f.Path, SpoolPath+"/")
			if name == "" || strings.Contains(name, "/") {
				return fmt.Errorf("the manifest names %s, which is not a file of the spool of the gateway", f.Path)
			}
		}
		if seen[f.Path] {
			return fmt.Errorf("the manifest names %s twice: the archive cannot be read in one way only", f.Path)
		}
		seen[f.Path] = true
		if f.Path == ControllerPath {
			controllers++
		}
		if err := checkFileSize(f.Size, fmt.Sprintf("the manifest says %s", f.Path)); err != nil {
			return err
		}
		if !validDigest(f.SHA256) {
			return fmt.Errorf("the manifest says %s has no usable checksum", f.Path)
		}
	}
	if controllers != 1 {
		return fmt.Errorf("the archive is not a backup of the deployment: the manifest names %s %d times, and it has to name %s once", ControllerPath, controllers, ControllerPath)
	}
	// A manifest of a versioned shape says whether the deployment had a
	// gateway: the reader does not derive it from the files of the archive.
	if manifest.SpoolPresent == nil {
		return fmt.Errorf("the manifest of the version %d does not say whether the deployment had a gateway", manifest.ManifestVersion)
	}
	// A manifest that says the deployment had no gateway cannot name a file
	// of the spool of the gateway: it describes an archive that cannot be
	// read in one way only.
	if !*manifest.SpoolPresent {
		for _, f := range manifest.Files {
			if strings.HasPrefix(f.Path, SpoolPath+"/") {
				return fmt.Errorf("the manifest says the deployment had no gateway, and it names %s, which is a file of the spool of the gateway", f.Path)
			}
		}
	}
	if err := validateSpoolCounts(manifest); err != nil {
		return err
	}
	return nil
}

// validateSpoolCounts checks that the counts of the records of the spool in
// the manifest agree with the files of the spool it names.
//
// The manifest counts the records of the spool by kind, and the files of the
// spool are named with their size and their checksum. A manifest whose
// counts do not agree with its own files describes a spool that is not there:
// the counts would be a guess, and a guess is not a recovery point.
//
// The files of the spool that are not records (the markers of the state, the
// state file itself) are described by their entries and are not counted as
// records: the listing of the gateway is the authority on the records, and it
// does not count them.
func validateSpoolCounts(manifest *Manifest) error {
	counts := map[string]int{}
	for _, f := range manifest.Files {
		if !strings.HasPrefix(f.Path, SpoolPath+"/") {
			continue
		}
		counts[spoolKind(strings.TrimPrefix(f.Path, SpoolPath+"/"))]++
	}
	kinds := map[string]bool{}
	for kind, count := range manifest.Spool {
		if count < 0 {
			return fmt.Errorf("the manifest counts %d %s records of the spool", count, kind)
		}
		kinds[kind] = true
	}
	for kind := range counts {
		if isRecordKind(kind) {
			kinds[kind] = true
		}
	}
	for kind := range kinds {
		if counts[kind] != manifest.Spool[kind] {
			return fmt.Errorf("the manifest counts %d %s records of the spool, its files hold %d", manifest.Spool[kind], kind, counts[kind])
		}
	}
	return nil
}

// validDigest reports whether a checksum is a SHA-256 of a file: 64 hex
// digits. A manifest that carries anything else cannot be checked against
// the file it names.
func validDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	for _, r := range digest {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// manifestEntry returns the entry of the manifest of a file of the archive.
func manifestEntry(manifest *Manifest, name string) (FileEntry, bool) {
	if manifest == nil {
		return FileEntry{}, false
	}
	for _, f := range manifest.Files {
		if f.Path == name {
			return f, true
		}
	}
	return FileEntry{}, false
}

// safePath refuses a path of the archive that would escape the directory it
// is restored into.
func safePath(name string) error {
	if name == "" {
		return errors.New("the archive carries a file without a name")
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
		return fmt.Errorf("%s is an absolute path", name)
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return fmt.Errorf("%s leaves the directory of the restore", name)
		}
	}
	return nil
}

// Restore writes the content of an archive into a new directory.
//
// The directory is new: a restore never writes over an existing one, and
// the live stores are never the target of a restore. The archive is verified
// first, so an incomplete or corrupt archive is refused before a file is
// written, and the files land in a temporary directory that is published with
// one move. The schema of the backup is checked before a file is written as
// well: a restore of a backup this build cannot read must not leave a staged
// restore behind that looks successful and is not.
func Restore(path, outDir string) (*Manifest, error) {
	return restoreArchive(path, outDir, nil)
}

// restoreHooks are the seams of the restore. The tests use them to change
// the archive between the verification of it and the extraction of it, which
// is the only way to reproduce a race a caller of the package cannot see.
type restoreHooks struct {
	// afterVerify runs after the archive has been verified and before it is
	// extracted.
	afterVerify func()
}

// restoreArchive reads an archive, checks it and writes it out.
func restoreArchive(path, outDir string, hooks *restoreHooks) (*Manifest, error) {
	if outDir == "" {
		return nil, errors.New("the directory of the restore is not named")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open the archive %s: %w", path, err)
	}
	defer f.Close()

	manifest, expected, err := verifyArchive(f, path)
	if err != nil {
		return nil, err
	}
	if err := CheckSchema(manifest.Controller.SchemaVersion); err != nil {
		return nil, err
	}
	if _, err := os.Stat(outDir); err == nil {
		return nil, fmt.Errorf("the directory %s already exists; refusing to write over it", outDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the directory %s cannot be used: %w", outDir, err)
	}
	if hooks != nil && hooks.afterVerify != nil {
		hooks.afterVerify()
	}

	parent := filepath.Dir(outDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", parent, err)
	}
	tmp, err := os.MkdirTemp(parent, ".restore-*")
	if err != nil {
		return nil, fmt.Errorf("create the directory of the restore: %w", err)
	}
	cleanup := func() { os.RemoveAll(tmp) }

	if err := extract(f, tmp, expected, path); err != nil {
		cleanup()
		return nil, err
	}
	// The spool of the gateway is a part of the restore even when it holds
	// nothing: the empty directory is what tells the deployment that it has
	// a gateway and a spool that holds no record. Nothing is put into it: a
	// file that is not a record of the gateway would be a record the gateway
	// does not know.
	if manifest.HasSpool() {
		spool := filepath.Join(tmp, filepath.FromSlash(SpoolPath))
		if err := os.MkdirAll(spool, 0o700); err != nil {
			cleanup()
			return nil, fmt.Errorf("create the spool of the gateway: %w", err)
		}
	}
	// The publication is one move: the directory of the restore appears
	// with its whole content, never half of it, and it replaces nothing.
	if err := publishDir(tmp, outDir); err != nil {
		cleanup()
		return nil, err
	}
	return manifest, nil
}

// extract writes the files of an archive into a directory and checks every
// file against the content the manifest describes.
//
// The check happens while the file is written and not before it: the content
// that lands on the disk is the content that was checked, and a file that
// does not match the checksum the manifest says stops the restore before
// anything is published.
func extract(f *os.File, dir string, expected map[string]content, path string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("read the archive %s again: %w", path, err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the archive %s is not readable: %w", path, err)
	}
	defer gz.Close()
	tw := tar.NewReader(gz)
	seen := map[string]bool{}
	limit := &sizeLimit{what: fmt.Sprintf("the archive %s", path)}
	for {
		header, err := tw.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the archive %s is corrupt: %w", path, err)
		}
		if err := checkTarEntry(header, path); err != nil {
			return err
		}
		if err := safePath(header.Name); err != nil {
			return fmt.Errorf("the archive %s carries an unusable path: %w", path, err)
		}
		want, ok := expected[header.Name]
		if !ok {
			return fmt.Errorf("the archive %s carries %s, which the manifest does not name", path, header.Name)
		}
		if err := checkEntrySize(header, path, limit); err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(header.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("create %s: %w", target, err)
		}
		h := sha256.New()
		size, err := io.Copy(io.MultiWriter(out, h), tw)
		if err != nil {
			out.Close()
			return fmt.Errorf("write %s: %w", target, err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("write %s: %w", target, err)
		}
		if size != want.size {
			return fmt.Errorf("the archive %s changed while it was read: %s has %d bytes, the manifest says %d", path, header.Name, size, want.size)
		}
		if hex.EncodeToString(h.Sum(nil)) != want.digest {
			return fmt.Errorf("the archive %s changed while it was read: %s does not match its checksum", path, header.Name)
		}
		seen[header.Name] = true
	}
	for name := range expected {
		if !seen[name] {
			return fmt.Errorf("the archive %s is incomplete: %s is missing", path, name)
		}
	}
	return nil
}

// CheckSchema reports whether this build can read a backup of the given
// schema version.
//
// A backup of an older schema is migrated forward on the next start, so it is
// accepted. A backup of a newer schema is not readable by this build and is
// refused: restoring it would leave a database this build cannot open.
func CheckSchema(schemaVersion int64) error {
	supported, err := store.SupportedSchemaVersion()
	if err != nil {
		return fmt.Errorf("read the schema version of this build: %w", err)
	}
	if schemaVersion > supported {
		return fmt.Errorf("the backup carries the schema version %d; this build speaks %d: the backup is of a newer controller", schemaVersion, supported)
	}
	return nil
}
