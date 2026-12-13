package quota_decision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The markers of a reservation are the durable facts about an attempt that
// has not ended yet: the release of an attempt that never reached a
// provider, the failed, the begun and the confirmed arming and the failed
// terminal commit. They mean something while the reservation exists and
// nothing after it, so the spool must not keep them once the reservation is
// gone: the spool holds the records of the attempts, not the bookkeeping of
// the attempts that ended.
func TestTheCommitLeavesNoMarkerInTheSpool(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	attempt := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"}
	reservation, err := outbox.reserve(attempt)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The attempt reached the provider: the reservation is armed.
	if err := outbox.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, armConfirmedNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arming confirmation is not on the disk: %v", err)
	}
	// The attempt ended: the event replaces the reservation.
	if _, err := outbox.commit(reservation, attempt); err != nil {
		t.Fatalf("commit: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the spool: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, eventPrefix) || name == statusName {
			continue
		}
		t.Fatalf("the spool holds %s after the commit: the markers of a reservation that ended must not stay", name)
	}
}
