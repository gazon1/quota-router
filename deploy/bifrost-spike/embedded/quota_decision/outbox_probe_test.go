package quota_decision

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The acceptance probe must use the production reserve and arm path and leave
// a reservation that normal recovery turns into one ambiguous event.
func TestTheAcceptanceProbeUsesTheProductionOutboxWriter(t *testing.T) {
	dir := t.TempDir()
	name, err := CreateArmedReservation(dir, ReservationProbe{
		RequestID: "probe-request", Attempt: 1, AttemptID: "probe-attempt",
		DecisionID: "probe-decision", Provider: "stub-account-a", Model: "probe-model",
	})
	if err != nil {
		t.Fatalf("CreateArmedReservation: %v", err)
	}
	if name != reservationFileName(usageEvent{RequestID: "probe-request", Attempt: 1}) {
		t.Fatalf("probe name = %q", name)
	}
	payload, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read probe reservation: %v", err)
	}
	var reservation usageReservation
	if err := json.Unmarshal(payload, &reservation); err != nil {
		t.Fatalf("parse probe reservation: %v", err)
	}
	if reservation.State != reservationStateArmed {
		t.Fatalf("reservation state = %q, want armed", reservation.State)
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(name))); !os.IsNotExist(err) {
		t.Fatalf("arm-intent veto survived a confirmed arm: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, armConfirmedNameOfReservation(name))); err != nil {
		t.Fatalf("arm-confirmed marker is missing: %v", err)
	}
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	events := reopened.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse recovered event: %v", err)
	}
	if event.RequestID != "probe-request" || event.Attempt != 1 || event.Outcome != outcomeAmbiguous {
		t.Fatalf("event = %+v", event)
	}
}
