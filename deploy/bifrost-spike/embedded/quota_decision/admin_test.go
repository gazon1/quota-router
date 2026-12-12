package quota_decision

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutboxAdminListsMetadataExportsAndArchives(t *testing.T) {
	dir := t.TempDir()
	event := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"}
	reservationName := reservationFileName(event)
	writeRecord(t, dir, reservationName, usageReservation{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", At: "2026-12-13T00:00:00Z",
		State: reservationStateUncertain,
	})
	deadName := deadFileName(eventFileName(event))
	deadPayload := `{"reason":"terminal refusal","event":{"request_id":"req-1","attempt":1,"secret":"must-not-be-listed"}}`
	if err := os.WriteFile(filepath.Join(dir, deadName), []byte(deadPayload), 0o600); err != nil {
		t.Fatalf("write dead letter: %v", err)
	}
	corruptName := corruptPrefix + eventFileName(event)
	if err := os.WriteFile(filepath.Join(dir, corruptName), []byte("corrupt-secret"), 0o600); err != nil {
		t.Fatalf("write corrupt record: %v", err)
	}

	records, err := InspectOutbox(dir)
	if err != nil {
		t.Fatalf("InspectOutbox: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %+v, want three", records)
	}
	encoded, _ := json.Marshal(records)
	if bytes.Contains(encoded, []byte("must-not-be-listed")) || bytes.Contains(encoded, []byte("corrupt-secret")) {
		t.Fatalf("metadata exposed payload data: %s", encoded)
	}

	var exported bytes.Buffer
	if err := ExportOutboxRecord(dir, deadName, &exported); err != nil {
		t.Fatalf("ExportOutboxRecord: %v", err)
	}
	if exported.String() != deadPayload {
		t.Fatalf("exported payload changed: %q", exported.String())
	}

	archivePath, err := ArchiveOutboxRecord(dir, reservationName)
	if err != nil {
		t.Fatalf("ArchiveOutboxRecord reservation: %v", err)
	}
	if !strings.HasPrefix(archivePath, dir+"-archive") {
		t.Fatalf("archive path = %q", archivePath)
	}
	if _, err := os.Stat(filepath.Join(dir, reservationName)); !os.IsNotExist(err) {
		t.Fatalf("uncertain reservation still active: %v", err)
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("archived reservation missing: %v", err)
	}
	if _, err := ArchiveOutboxRecord(dir, deadName); err != nil {
		t.Fatalf("ArchiveOutboxRecord dead: %v", err)
	}
}

func TestOutboxAdminRefusesPendingAndArmedReservations(t *testing.T) {
	dir := t.TempDir()
	event := usageEvent{RequestID: "req-1", Attempt: 1}
	pending := eventFileName(event)
	writeRecord(t, dir, pending, usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
	if _, err := ArchiveOutboxRecord(dir, pending); err == nil {
		t.Fatal("pending event was archived")
	}
	reservation := reservationFileName(event)
	writeRecord(t, dir, reservation, usageReservation{
		RequestID: "req-1", Attempt: 1, At: "2026-12-13T00:00:00Z", State: reservationStateArmed,
	})
	if _, err := ArchiveOutboxRecord(dir, reservation); err == nil {
		t.Fatal("armed reservation was archived as uncertain")
	}
}
