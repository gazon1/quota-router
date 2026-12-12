package quota_decision

import (
	"encoding/json"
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

// ArchiveOutboxRecord moves an explicitly selected dead, corrupt or uncertain
// record out of the active spool. The archive is a sibling directory, so the
// evidence is preserved while active readiness can recover after operator
// acknowledgement.
func ArchiveOutboxRecord(dir, name string) (string, error) {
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
	if err := os.MkdirAll(archive, 0o700); err != nil {
		return "", fmt.Errorf("create outbox archive: %w", err)
	}
	target := filepath.Join(archive, name)
	if _, err := os.Stat(target); err == nil {
		target += ".archived"
	}
	if err := os.Rename(filepath.Join(dir, name), target); err != nil {
		return "", fmt.Errorf("archive outbox record %s: %w", name, err)
	}
	if err := syncDirectory(dir); err != nil {
		return "", err
	}
	if err := syncDirectory(archive); err != nil {
		return "", err
	}
	return target, nil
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
