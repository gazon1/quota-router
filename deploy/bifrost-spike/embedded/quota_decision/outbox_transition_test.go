package quota_decision

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeRecord writes a record of the spool on the disk, the way a crash of a
// previous run of the gateway leaves it behind.
func writeRecord(t *testing.T, dir string, name string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal the record %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
		t.Fatalf("write the record %s: %v", name, err)
	}
}

// The commit of a reservation is one transition: the event of the attempt
// replaces the reservation. A failure of the removal of the reservation must
// not hide the event from the spool: the event is on the disk, so it waits
// for the delivery, and the background retry delivers it.
func TestTheCommitKeepsTheEventWhenTheReservationCannotBeRemoved(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.removeErr = os.ErrPermission
	fs.removeErrFor = reservation
	name, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Outcome: outcomeSuccess})
	if err == nil {
		t.Fatal("the commit reported success, want the error of the file system")
	}
	if name == "" {
		t.Fatal("the commit returned no name: the event is on the disk and it must be known")
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want 1: the event must not disappear from the spool", pending)
	}
	events := outbox.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want the event of the attempt", len(events))
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatalf("the event is not on the disk: %v", err)
	}
	if state := outbox.status(); state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a failed removal")
	}
}

// A flush of the directory that fails after the removal of the reservation
// does not undo the event either: the event is on the disk and it waits for
// the delivery. The reservation is gone from the directory, so it leaves the
// state of the spool as well.
func TestTheCommitKeepsTheEventWhenTheDirectoryCannotBeFlushed(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The write of the event flushes the directory once, and the removal of
	// the reservation flushes it a second time: the second flush is the one
	// that fails.
	fs.syncDirErr = os.ErrPermission
	fs.syncDirErrAfter = fs.syncDirCalls + 1
	name, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Outcome: outcomeSuccess})
	if err == nil {
		t.Fatal("the commit reported success, want the error of the file system")
	}
	if name == "" {
		t.Fatal("the commit returned no name: the event is on the disk and it must be known")
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want 1: the event must not disappear from the spool", pending)
	}
	state := outbox.status()
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0: the reservation is gone from the directory", state.Reservations)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a failed flush")
	}
}

// A crash between the write of the event and the removal of the reservation
// leaves both files on the disk. The event wins: it carries the real outcome
// of the attempt, and it is never replaced with an ambiguous one.
func TestTheRecoveryPrefersTheEventOverTheReservation(t *testing.T) {
	dir := t.TempDir()
	attempt := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"}
	writeRecord(t, dir, reservationFileName(attempt), usageReservation{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m",
	})
	writeRecord(t, dir, eventFileName(attempt), usageEvent{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Outcome: outcomeSuccess,
		StreamState: "not_streamed",
	})
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.Pending != 1 {
		t.Fatalf("pending = %d, want the event of the attempt", state.Pending)
	}
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0: the reservation is dropped", state.Reservations)
	}
	events := outbox.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want the event of the attempt", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse the event: %v", err)
	}
	if event.Outcome != outcomeSuccess {
		t.Fatalf("outcome = %q, want %q: the event must not become ambiguous", event.Outcome, outcomeSuccess)
	}
	if _, err := os.Stat(filepath.Join(dir, reservationFileName(attempt))); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
}

// A spool that is full of reservations can still recover them: the
// reservation is replaced by the event of its attempt, and the replacement
// needs no free place in the bound.
func TestTheRecoveryPromotesAReservationWithoutAFreeSlot(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := first.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The attempt reached the provider: the reservation is armed.
	if err := first.arm(name); err != nil {
		t.Fatalf("arm: %v", err)
	}
	if state := first.status(); state.Reservations != 1 {
		t.Fatalf("reservations = %d, want 1", state.Reservations)
	}
	restarted, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 1 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want one pending event and no reservation", state)
	}
	events := restarted.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want the event of the reservation", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse the event: %v", err)
	}
	if event.Outcome != outcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q: an attempt of an unknown outcome is ambiguous", event.Outcome, outcomeAmbiguous)
	}
	if state := restarted.status(); state.Pending != 1 {
		t.Fatalf("pending = %d, want 1", state.Pending)
	}
}

// Every reservation of a full spool is recovered: the spool does not lose
// the attempts it promised to report because it has no free place left.
func TestTheRecoveryPromotesEveryReservationOfAFullSpool(t *testing.T) {
	dir := t.TempDir()
	const attempts = 4
	first, err := openUsageOutbox(dir, attempts, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	for index := 0; index < attempts; index++ {
		name := fmt.Sprintf("req-%d", index)
		reservation, err := first.reserve(usageEvent{RequestID: name, Attempt: 1})
		if err != nil {
			t.Fatalf("reserve %s: %v", name, err)
		}
		// The attempt reached the provider: the reservation is armed.
		if err := first.arm(reservation); err != nil {
			t.Fatalf("arm %s: %v", name, err)
		}
	}
	restarted, err := openUsageOutbox(dir, attempts, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != attempts || state.Reservations != 0 {
		t.Fatalf("state = %+v, want %d pending events and no reservation", state, attempts)
	}
	if got := len(restarted.events()); got != attempts {
		t.Fatalf("events = %d, want %d", got, attempts)
	}
	if _, bytes := restarted.counts(); bytes <= 0 {
		t.Fatalf("bytes = %d, want the size of the recovered events", bytes)
	}
}

// A reservation whose content does not match its name is not the attempt it
// claims to be: it is quarantined, and it is never converted into an event
// and never delivered to the Controller.
func TestTheRecoveryQuarantinesAReservationWithAForeignIdentity(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		reserve usageReservation
	}{
		{
			name:    "another request",
			file:    reservationFileName(usageEvent{RequestID: "req-1", Attempt: 1}),
			reserve: usageReservation{RequestID: "req-2", Attempt: 1},
		},
		{
			name:    "another attempt",
			file:    reservationFileName(usageEvent{RequestID: "req-1", Attempt: 1}),
			reserve: usageReservation{RequestID: "req-1", Attempt: 2},
		},
		{
			name:    "another hash",
			file:    reservationFileName(usageEvent{RequestID: "req-2", Attempt: 1}),
			reserve: usageReservation{RequestID: "req-1", Attempt: 1},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRecord(t, dir, testCase.file, testCase.reserve)
			outbox, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if state.Pending != 0 || state.Reservations != 0 {
				t.Fatalf("state = %+v, want no event and no reservation", state)
			}
			if state.Corrupt != 1 {
				t.Fatalf("corrupt = %d, want 1: the reservation was quarantined", state.Corrupt)
			}
			if state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a quarantine")
			}
			if got := len(outbox.events()); got != 0 {
				t.Fatalf("events = %d, want none: the reservation is never delivered", got)
			}
		})
	}
}

// The release of a reservation is durable: an attempt that never reached a
// provider does not become an ambiguous usage event after a restart.
func TestTheReleaseOfAReservationSurvivesTheRestart(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := first.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := first.release(reservation); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 0 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want no event and no reservation: the attempt never happened", state)
	}
	if got := len(restarted.events()); got != 0 {
		t.Fatalf("events = %d, want none: a cancelled attempt is not a usage event", got)
	}
}

// A release whose removal fails still protects the attempt: the marker of the
// release is on the disk, so the recovery drops the reservation instead of
// reporting an attempt that never reached a provider.
func TestTheReleaseProtectsTheAttemptWhenTheRemovalFails(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.removeErr = os.ErrPermission
	fs.removeErrFor = reservation
	if err := outbox.release(reservation); err == nil {
		t.Fatal("the release reported success, want the error of the file system")
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 0 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want no event and no reservation: the attempt never happened", state)
	}
	if got := len(restarted.events()); got != 0 {
		t.Fatalf("events = %d, want none: a cancelled attempt is not a usage event", got)
	}
}

// The quarantined files are records of the spool: they take a place in its
// bound, so a spool that loses files cannot grow past the bound it promised.
func TestTheBoundCountsTheQuarantinedFiles(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("break the event file: %v", err)
	}
	if err := outbox.quarantine(name); err != nil {
		t.Fatalf("quarantine: %v", err)
	}
	state := outbox.status()
	if state.Corrupt != 1 {
		t.Fatalf("corrupt = %d, want 1", state.Corrupt)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the event was stored, want a refusal at the bound of the spool")
	}
	if _, err := outbox.reserve(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the reservation was stored, want a refusal at the bound of the spool")
	}
	// The quarantined file stays on the disk and keeps the spool unhealthy
	// across the restart.
	restarted, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state = restarted.status()
	if state.Corrupt != 1 {
		t.Fatalf("corrupt = %d, want 1: the quarantined file survives the restart", state.Corrupt)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool with a quarantined file")
	}
	if _, err := restarted.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the event was stored, want a refusal at the bound of the spool")
	}
}

// A marker of an earlier reservation of the same identity does not release a
// later one: the attempt of the later reservation is a new attempt, and it
// must be reported.
func TestAMarkerOfAnEarlierReservationDoesNotReleaseALaterOne(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The removal of the reservation fails: the marker of the release stays
	// on the disk.
	fs.removeErr = os.ErrPermission
	fs.removeErrFor = reservation
	if err := outbox.release(reservation); err == nil {
		t.Fatal("the release reported success, want the error of the file system")
	}
	fs.removeErr = nil
	fs.removeErrFor = ""
	// The same attempt is reserved again: it is a new reservation, and the
	// marker of the earlier one does not release it.
	second, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve again: %v", err)
	}
	// The second attempt reached the provider: the reservation is armed.
	if err := outbox.arm(second); err != nil {
		t.Fatalf("arm: %v", err)
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 1 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want the event of the new reservation", state)
	}
	events := restarted.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want the event of the new reservation", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse the event: %v", err)
	}
	if event.Outcome != outcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q: the attempt of the new reservation is unknown", event.Outcome, outcomeAmbiguous)
	}
}

// The event of a reported attempt leaves the spool with its reservation: the
// reservation of an attempt that is already on record is a leftover, and it
// must not become an ambiguous event of an attempt that is already reported.
func TestTheRemovalOfAnEventDropsItsReservation(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The removal of the reservation fails: the event is on the disk and the
	// reservation stays on the disk as well.
	fs.removeErr = os.ErrPermission
	fs.removeErrFor = reservation
	name, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Outcome: outcomeSuccess})
	if err == nil {
		t.Fatal("the commit reported success, want the error of the file system")
	}
	fs.removeErr = nil
	fs.removeErrFor = ""
	// The Controller accepts the event: it leaves the spool, and the
	// reservation of the attempt leaves it as well.
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	state := outbox.status()
	if state.Pending != 0 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want an empty spool", state)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if got := len(restarted.events()); got != 0 {
		t.Fatalf("events = %d, want none: the attempt is already on record", got)
	}
}
