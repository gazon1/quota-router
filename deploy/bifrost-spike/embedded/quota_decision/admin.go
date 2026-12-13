package quota_decision

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// AdminRecord is the safe metadata view of one active spool file. It never
// contains payloads, prompts, provider responses or credentials.
type AdminRecord struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Size      int64  `json:"size"`
	Reason    string `json:"reason,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
}

// InspectOutbox lists the active records without exposing their payloads.
func InspectOutbox(dir string) ([]AdminRecord, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read usage outbox: %w", err)
	}
	records := make([]AdminRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		kind := adminKind(name)
		if kind == "" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("stat usage outbox record %s: %w", name, err)
		}
		record := AdminRecord{Name: name, Kind: kind, Size: info.Size()}
		switch kind {
		case "dead":
			payload, err := os.ReadFile(filepath.Join(dir, name))
			if err == nil {
				var wrapper struct {
					Reason string          `json:"reason"`
					Event  json.RawMessage `json:"event"`
				}
				if json.Unmarshal(payload, &wrapper) == nil {
					record.Reason = wrapper.Reason
					var event usageEvent
					if json.Unmarshal(wrapper.Event, &event) == nil {
						record.RequestID, record.Attempt = event.RequestID, event.Attempt
					}
				}
			}
		case "reservation":
			payload, err := os.ReadFile(filepath.Join(dir, name))
			if err == nil {
				var reservation usageReservation
				if json.Unmarshal(payload, &reservation) == nil {
					record.RequestID, record.Attempt = reservation.RequestID, reservation.Attempt
					record.Uncertain = reservation.State == reservationStateUncertain
					if !record.Uncertain {
						record.Uncertain = markerExists(dir, name, commitFailedPrefix)
					}
				}
			}
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Name < records[j].Name })
	return records, nil
}

func adminKind(name string) string {
	switch {
	case strings.HasPrefix(name, eventPrefix):
		return "pending"
	case strings.HasPrefix(name, deadPrefix):
		return "dead"
	case strings.HasPrefix(name, resvPrefix):
		return "reservation"
	case isCorruptName(name):
		return "corrupt"
	default:
		return ""
	}
}

func markerExists(dir, reservation, prefix string) bool {
	suffix := strings.TrimPrefix(reservation, resvPrefix)
	_, err := os.Stat(filepath.Join(dir, prefix+suffix))
	return err == nil
}

// ExportOutboxRecord copies one exact active record to the writer. Export is
// explicit and separate from list, so routine inspection never prints payloads.
func ExportOutboxRecord(dir, name string, out io.Writer) error {
	if filepath.Base(name) != name || adminKind(name) == "" {
		return fmt.Errorf("invalid outbox record name %q", name)
	}
	payload, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return fmt.Errorf("read outbox record %s: %w", name, err)
	}
	_, err = out.Write(payload)
	return err
}

// archiveOps are the file system operations of the archiving.
//
// The operations are a parameter and not a second file system: the tests
// inject a failure of one of them to prove that a broken archive never
// destroys the only copy of a record, and the production path is the host.
type archiveOps struct {
	// mkdirAll creates the directory of the archive.
	mkdirAll func(string, os.FileMode) error
	// publish puts the record under the given name of the archive without
	// overwriting an existing file. It fails with os.ErrExist when the name
	// is taken.
	publish func(source, target string) error
	// remove removes a file.
	remove func(string) error
	// syncDir flushes the directory itself, so a change of its names
	// survives a crash of the operating system.
	syncDir func(string) error
}

// hostArchiveOps returns the operations of the host.
func hostArchiveOps() archiveOps {
	return archiveOps{
		mkdirAll: os.MkdirAll,
		publish:  publishArchiveFile,
		remove:   os.Remove,
		syncDir:  syncDirectory,
	}
}

// archiveNameAttempts is the number of names the archiving tries before it
// gives up. Every attempt is a name the kernel reserved, so a collision never
// costs the evidence of an earlier archive.
const archiveNameAttempts = 100

// ArchiveOutboxRecord moves an explicitly selected dead, corrupt or uncertain
// record out of the active spool. The archive is a sibling directory, so the
// evidence is preserved while active readiness can recover after operator
// acknowledgement.
//
// The move never overwrites an archive. The name of the destination is
// created by the kernel itself, so a name that is taken is never reused and
// two operators cannot race for the same evidence. The record leaves the
// spool only after the archive holds it and the archive directory is
// flushed, so a failure of the move leaves the only copy of the record in
// place.
//
// Only the record itself is moved. The markers of the attempt stay in the
// spool: they carry what happened to the attempt, and an operator reads them
// to judge what the archive means.
func ArchiveOutboxRecord(dir, name string) (string, error) {
	return archiveOutboxRecord(dir, name, hostArchiveOps())
}

// archiveOutboxRecord moves one record of the spool into the archive.
func archiveOutboxRecord(dir, name string, ops archiveOps) (string, error) {
	if filepath.Base(name) != name || adminKind(name) == "" {
		return "", fmt.Errorf("invalid outbox record name %q", name)
	}
	kind := adminKind(name)
	if kind == "pending" {
		return "", fmt.Errorf("pending events must be delivered or dead-lettered, not archived")
	}
	if kind == "reservation" {
		payload, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("read reservation %s: %w", name, err)
		}
		var reservation usageReservation
		if json.Unmarshal(payload, &reservation) != nil {
			return "", fmt.Errorf("reservation %s is not readable", name)
		}
		uncertain := reservation.State == reservationStateUncertain || markerExists(dir, name, commitFailedPrefix)
		if !uncertain {
			return "", fmt.Errorf("reservation %s is not explicitly uncertain", name)
		}
	}
	archive := dir + "-archive"
	created, err := ensureArchiveDir(archive, ops)
	if err != nil {
		return "", err
	}
	if created {
		// The archive directory itself has to survive a crash of the
		// operating system, so the directory that holds it is flushed.
		if err := ops.syncDir(filepath.Dir(archive)); err != nil {
			return "", fmt.Errorf("flush the parent of the outbox archive: %w", err)
		}
	}
	source := filepath.Join(dir, name)
	target, err := publishArchiveRecord(source, archive, name, ops)
	if err != nil {
		return "", fmt.Errorf("archive outbox record %s: %w", name, err)
	}
	// The archive holds the record and the directory that holds it is
	// flushed: the evidence is durable before the spool gives up its copy.
	if err := ops.syncDir(archive); err != nil {
		return "", fmt.Errorf("flush the outbox archive %s: %w", archive, err)
	}
	if err := ops.remove(source); err != nil {
		return "", fmt.Errorf("remove the archived record %s: %w", name, err)
	}
	// Both directories that take part in the move are flushed after it.
	if err := ops.syncDir(dir); err != nil {
		return "", fmt.Errorf("flush the usage outbox %s: %w", dir, err)
	}
	if err := ops.syncDir(archive); err != nil {
		return "", fmt.Errorf("flush the outbox archive %s: %w", archive, err)
	}
	return target, nil
}

// ensureArchiveDir creates the directory of the archive and reports whether
// it had to create it.
func ensureArchiveDir(archive string, ops archiveOps) (bool, error) {
	if _, err := os.Stat(archive); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat the outbox archive: %w", err)
	}
	if err := ops.mkdirAll(archive, 0o700); err != nil {
		return false, fmt.Errorf("create outbox archive: %w", err)
	}
	return true, nil
}

// publishArchiveRecord puts the record into the archive under a free name.
//
// The name is created by the kernel, so an existing archive is never
// overwritten: a name that is taken is suffixed until a free one is found.
func publishArchiveRecord(source, archive, name string, ops archiveOps) (string, error) {
	for index := 0; index < archiveNameAttempts; index++ {
		target := filepath.Join(archive, archiveCandidate(name, index))
		err := ops.publish(source, target)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return target, nil
	}
	return "", fmt.Errorf("no free archive name for the outbox record %s", name)
}

// archiveCandidate is the name of the archive of a record. The first name is
// the name of the record itself, the next ones carry a suffix, so a second
// record of the same name never lands on the evidence of the first one.
func archiveCandidate(name string, index int) string {
	switch index {
	case 0:
		return name
	case 1:
		return name + ".archived"
	default:
		return fmt.Sprintf("%s.archived.%d", name, index)
	}
}

// publishArchiveFile puts the record under the given name of the archive.
//
// The record is linked into the archive: the archive and the spool share the
// same file until the spool gives up its copy, so a failure never leaves the
// record without a copy. A file system without hard links, or a spool and an
// archive on different devices, fall back to a copy into a name the kernel
// reserves.
func publishArchiveFile(source, target string) error {
	err := os.Link(source, target)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
		return err
	}
	if copyErr := copyArchiveFile(source, target); copyErr != nil {
		return fmt.Errorf("%w (the archive link failed: %v)", copyErr, err)
	}
	return nil
}

// copyArchiveFile copies the record into a name the kernel reserves.
//
// The name is created with O_EXCL, so an existing archive is never
// overwritten, and the content is flushed before the copy is published.
func copyArchiveFile(source, target string) error {
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	payload, err := os.ReadFile(source)
	if err != nil {
		_ = os.Remove(target)
		return err
	}
	if _, err := file.Write(payload); err != nil {
		_ = os.Remove(target)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

func syncDirectory(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	if err := handle.Sync(); err != nil {
		return fmt.Errorf("flush directory %s: %w", dir, err)
	}
	return nil
}
