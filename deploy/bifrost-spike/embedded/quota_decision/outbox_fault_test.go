package quota_decision

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The transitions of the spool are the places where the file system can
// fail. Every one of them is checked here with a broken file system: the
// state of the spool right after the failure, and the state of the spool
// after the gateway was restarted and read the disk again.
//
// The fault breaks one operation of one record and fires once: a failure of
// the file system is a moment, and the retry of the operation has to work.
type faultFS struct {
	osOutboxFS
	// op is the operation that fails: write, sync, close, rename, remove or
	// syncDir.
	op string
	// target is the record the fault applies to. An empty target means every
	// record.
	target string
	// targetPrefix is the prefix of the records the fault applies to. It is
	// used when the name of the record is only known by its kind, like the
	// marker of a released reservation.
	targetPrefix string
	err          error
	// armed is set when the fault starts to fire: the setup of a test must
	// not break the file system of the transition it wants to break.
	armed bool
	// sticky keeps the fault alive: the operation fails every time. A file
	// system that is broken for good is a different case than a moment.
	sticky bool
	// partial breaks the write in the middle: the file on the disk holds
	// half of the record and the rest of it is lost. A half record is not a
	// record, and the case proves that it is never delivered as one.
	partial bool
	// skip is the number of the matching operations that pass before the
	// fault starts to fire. The arming of a reservation writes the same file
	// as the reservation, so the fault of the arming skips the write of the
	// reservation itself.
	skip int
	// matched counts the matching operations, and fired says that the fault
	// already fired.
	matched int
	fired   bool
	// rules holds additional faults. A combination needs more than one broken
	// operation, while the single-fault tests keep the fields above.
	rules []*faultRule
}

// faultRule is one operation of a fault plan. It has the same matching and
// firing rules as the primary fault of faultFS.
type faultRule struct {
	op           string
	target       string
	targetPrefix string
	err          error
	sticky       bool
	skip         int
	matched      int
	fired        bool
}

func (f *faultFS) matches(target string) bool {
	if f.target == "" && f.targetPrefix == "" {
		return true
	}
	if f.targetPrefix != "" {
		return strings.HasPrefix(target, f.targetPrefix)
	}
	return target == f.target || sanitizeName(target) == f.target
}

func (f *faultFS) failure(op string, target string) (error, bool) {
	if !f.armed {
		return nil, false
	}
	if f.op == op && f.matches(target) {
		if f.matched < f.skip {
			f.matched++
		} else if !f.fired || f.sticky {
			f.fired = true
			return f.err, true
		}
	}
	for _, rule := range f.rules {
		if rule.op != op || !rule.matches(target) {
			continue
		}
		if rule.matched < rule.skip {
			rule.matched++
			continue
		}
		if rule.fired && !rule.sticky {
			continue
		}
		rule.fired = true
		return rule.err, true
	}
	return nil, false
}

func (f *faultRule) matches(target string) bool {
	if f.target == "" && f.targetPrefix == "" {
		return true
	}
	if f.targetPrefix != "" {
		return strings.HasPrefix(target, f.targetPrefix)
	}
	return target == f.target || sanitizeName(target) == f.target
}

func (f *faultFS) createTemp(dir, pattern string) (outboxFile, error) {
	target := strings.TrimSuffix(strings.TrimPrefix(pattern, tempPrefix), "-*")
	if err, fail := f.failure("create", target); fail {
		return nil, err
	}
	file, err := f.osOutboxFS.createTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	// The name of the temporary file carries the name of the record, so the
	// fault can break the write of one record and not the writes of the
	// others.
	return &faultFile{outboxFile: file, owner: f, target: target}, nil
}

func (f *faultFS) rename(oldPath, newPath string) error {
	if err, fail := f.failure("rename", filepath.Base(newPath)); fail {
		return err
	}
	return f.osOutboxFS.rename(oldPath, newPath)
}

func (f *faultFS) remove(name string) error {
	if err, fail := f.failure("remove", filepath.Base(name)); fail {
		return err
	}
	return f.osOutboxFS.remove(name)
}

func (f *faultFS) syncDir(dir string) error {
	if err, fail := f.failure("syncDir", ""); fail {
		return err
	}
	return f.osOutboxFS.syncDir(dir)
}

func (f *faultFS) readFile(name string) ([]byte, error) {
	if err, fail := f.failure("readFile", filepath.Base(name)); fail {
		return nil, err
	}
	return f.osOutboxFS.readFile(name)
}

// faultFile is a file of the host with a broken operation.
type faultFile struct {
	outboxFile
	owner  *faultFS
	target string
}

// commitSyncFailFS fails the directory flush that immediately follows the
// rename of one record, which is the exact event commit boundary.
type commitSyncFailFS struct {
	osOutboxFS
	target string
	fail   bool
	calls  int
}

func (f *commitSyncFailFS) rename(oldPath, newPath string) error {
	if err := f.osOutboxFS.rename(oldPath, newPath); err != nil {
		return err
	}
	if filepath.Base(newPath) == f.target {
		f.fail = true
	}
	return nil
}

func (f *commitSyncFailFS) syncDir(dir string) error {
	f.calls++
	if f.fail {
		f.fail = false
		return os.ErrPermission
	}
	return f.osOutboxFS.syncDir(dir)
}

func (f *faultFile) Write(payload []byte) (int, error) {
	if err, fail := f.owner.failure("write", f.target); fail {
		if f.owner.partial {
			// The write breaks in the middle: the file on the disk holds half
			// of the record and the rest of it never arrives.
			half := len(payload) / 2
			if _, writeErr := f.outboxFile.Write(payload[:half]); writeErr != nil {
				return 0, writeErr
			}
			return half, err
		}
		return 0, err
	}
	return f.outboxFile.Write(payload)
}

func (f *faultFile) sync() error {
	if err, fail := f.owner.failure("sync", f.target); fail {
		return err
	}
	return f.outboxFile.sync()
}

func (f *faultFile) close() error {
	if err, fail := f.owner.failure("close", f.target); fail {
		return err
	}
	return f.outboxFile.close()
}

// spoolFiles returns the names of the files of the spool on the disk.
func spoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the spool: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// recordNames returns the names of the records of the spool, without the
// files that are not records: the state of the spool and the temporary files
// of a crash are not records.
func recordNames(names []string) []string {
	records := make([]string, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, tempPrefix) || strings.HasPrefix(name, releasedPrefix) || strings.HasPrefix(name, armFailedPrefix) || strings.HasPrefix(name, armIntentPrefix) || strings.HasPrefix(name, armConfirmedPrefix) || strings.HasPrefix(name, commitFailedPrefix) || name == statusName || name == statusErrorName {
			continue
		}
		records = append(records, name)
	}
	return records
}

// The reservation of an attempt that is not recorded is not an attempt. A
// write of the reservation that fails must leave nothing behind: the
// recovery would otherwise report an attempt that never reached a provider.
func TestTheReservationThatCouldNotBeWrittenLeavesNothingBehind(t *testing.T) {
	for _, op := range []string{"create", "write", "sync", "close", "rename"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: op, err: os.ErrPermission}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			fs.armed = true
			name, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
			if err == nil {
				t.Fatal("the reservation reported success, want the error of the file system")
			}
			if name != "" {
				t.Fatalf("the reservation returned the name %q, want no name: the attempt was not recorded", name)
			}
			if state := outbox.status(); state.Reservations != 0 {
				t.Fatalf("reservations = %d, want 0: the state of the spool must not hold what it did not write", state.Reservations)
			}
			if state := outbox.status(); state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed write")
			}
			if records := recordNames(spoolFiles(t, dir)); len(records) != 0 {
				t.Fatalf("the disk holds %v, want no record: the attempt never happened", records)
			}
			// The gateway restarts: the attempt is still not an attempt.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending != 0 || state.Reservations != 0 {
				t.Fatalf("pending = %d, reservations = %d, want 0: the attempt never happened", state.Pending, state.Reservations)
			}
		})
	}
}

// A commit that did not publish a durable event leaves the reservation
// uncertain and produces no pending record. The callback never falls through
// to HTTP delivery after such an error.
func TestTheCommitThatCouldNotBeWrittenLeavesTheReservationUncertain(t *testing.T) {
	for _, op := range []string{"create", "write", "sync", "close", "rename"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: op, err: os.ErrPermission}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
			if err != nil {
				t.Fatalf("reserve: %v", err)
			}
			if err := outbox.arm(reservation); err != nil {
				t.Fatalf("arm: %v", err)
			}
			fs.armed = true
			if _, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}); err == nil {
				t.Fatal("the commit reported success, want the filesystem error")
			}
			fs.armed = false
			if err := outbox.markCommitFailed(reservation, os.ErrPermission); err != nil {
				t.Fatalf("mark commit failed: %v", err)
			}
			state := outbox.status()
			if state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 {
				t.Fatalf("state = %+v, want one uncertain reservation and no pending event", state)
			}
			if state.Healthy {
				t.Fatal("the spool is healthy after a failed commit")
			}
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state = reopened.status()
			if state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 {
				t.Fatalf("reopened state = %+v, want the same uncertainty", state)
			}
			if events := reopened.events(); len(events) != 0 {
				t.Fatalf("events = %d, want none", len(events))
			}
		})
	}
}

// A directory flush failure after the event rename is not a confirmed durable
// commit. The event is removed or protected by the commit-failed marker, and
// the reservation remains uncertain.
func TestTheCommitDirectoryFlushIsNotDurable(t *testing.T) {
	dir := t.TempDir()
	event := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}
	fs := &commitSyncFailFS{target: eventFileName(event)}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := outbox.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	fs.fail = true
	if _, err := outbox.commit(reservation, event); err == nil {
		t.Fatalf("commit reported success, want the failed event directory flush (calls=%d fail=%v)", fs.calls, fs.fail)
	}
	if err := outbox.markCommitFailed(reservation, os.ErrPermission); err != nil {
		t.Fatalf("mark commit failed: %v", err)
	}
	if state := outbox.status(); state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 {
		t.Fatalf("state = %+v, want one uncertain reservation and no pending event", state)
	}
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if state := reopened.status(); state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 {
		t.Fatalf("reopened state = %+v, want the same uncertainty", state)
	}
	if events := reopened.events(); len(events) != 0 {
		t.Fatalf("events = %d, want none", len(events))
	}
}

// A failure to remove the reservation after the event is durable leaves the
// event pending. Recovery keeps the full event and drops the leftover
// reservation.
func TestTheCommitKeepsTheDurableEventWhenReservationRemovalFails(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := outbox.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	fs.armed = true
	fs.rules = []*faultRule{{op: "remove", target: reservation, err: os.ErrPermission, sticky: true}}
	name, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
	if err == nil || name == "" {
		t.Fatalf("commit = %q, %v; want a durable event and a cleanup error", name, err)
	}
	if state := outbox.status(); state.Pending != 1 {
		t.Fatalf("pending = %d, want the durable event", state.Pending)
	}
	fs.rules = nil
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Pending != 1 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want the event and no reservation", state)
	}
}

// The release of a reservation drops the reservation of an attempt that
// never reached a provider. A failure of the release must not leave a
// reservation that the recovery would report as an attempt with an unknown
// outcome: the attempt never happened.
func TestTheReleaseThatCouldNotBeFinishedLeavesNoAmbiguousAttempt(t *testing.T) {
	for _, op := range []string{"write", "sync", "close", "rename", "remove", "syncDir"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: op, err: os.ErrPermission}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
			if err != nil {
				t.Fatalf("reserve: %v", err)
			}
			fs.armed = true
			if err := outbox.release(reservation); err == nil {
				t.Fatal("the release reported success, want the error of the file system")
			}
			if state := outbox.status(); state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed release")
			}
			// The release is tried again: the file system works again.
			if err := outbox.release(reservation); err != nil {
				t.Fatalf("the second release failed: %v", err)
			}
			if state := outbox.status(); state.Reservations != 0 {
				t.Fatalf("reservations = %d, want 0 after the release", state.Reservations)
			}
			// The gateway restarts: the attempt is not an attempt.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending != 0 {
				t.Fatalf("pending = %d, want 0: the attempt never reached a provider", state.Pending)
			}
			if state.Reservations != 0 {
				t.Fatalf("reservations = %d, want 0: the reservation was released", state.Reservations)
			}
			if records := recordNames(spoolFiles(t, dir)); len(records) != 0 {
				t.Fatalf("the disk holds %v, want no record of an attempt that never happened", records)
			}
		})
	}
}

// The removal of a delivered event is the last step of the delivery. A
// failure of the removal keeps the event in the spool: the Controller
// deduplicates the second report, and the event is not lost.
func TestTheRemovalThatCouldNotBeFinishedKeepsTheEvent(t *testing.T) {
	for _, op := range []string{"remove", "syncDir"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: op, err: os.ErrPermission}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
			if err != nil {
				t.Fatalf("store: %v", err)
			}
			fs.armed = true
			if err := outbox.remove(name); err == nil {
				t.Fatal("the removal reported success, want the error of the file system")
			}
			if state := outbox.status(); state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed removal")
			}
			// The gateway restarts: the event is either delivered or still
			// there, but it is never lost.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending > 1 {
				t.Fatalf("pending = %d, want at most 1: the event must not be duplicated", state.Pending)
			}
			if state.Pending == 1 {
				if len(reopened.events()) != 1 {
					t.Fatalf("the spool holds %d events, want the one event of the attempt", len(reopened.events()))
				}
			}
		})
	}
}

// A dead letter is the refusal of the Controller. The event it carries is
// not destroyed: a failure of the write of the dead letter keeps the event
// in the spool, and a failure of the removal of the event leaves both files
// on the disk, where the recovery prefers the dead letter.
func TestTheDeadLetterThatCouldNotBeFinishedKeepsTheEvent(t *testing.T) {
	for _, op := range []string{"write", "sync", "close", "rename", "remove", "syncDir"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: op, err: os.ErrPermission}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
			if err != nil {
				t.Fatalf("store: %v", err)
			}
			fs.armed = true
			if err := outbox.deadLetter(name, "the controller refused the event"); err == nil {
				t.Fatal("the dead letter reported success, want the error of the file system")
			}
			// The gateway restarts: the event is on record once, either as a
			// pending event or as a dead letter.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending+state.DeadLetter != 1 {
				t.Fatalf("pending = %d, dead letters = %d, want 1: the event must not be lost and must not be duplicated", state.Pending, state.DeadLetter)
			}
			if state.DeadLetter == 1 && state.Pending != 0 {
				t.Fatalf("pending = %d, dead letters = 1: the dead letter is the final state of the event", state.Pending)
			}
		})
	}
}

// An arming-intent marker whose rename succeeded but whose directory flush
// failed stops the transition before the reservation becomes armed. Recovery
// sees the surviving veto and keeps the attempt out of usage accounting.
func TestAnArmingIntentWithAFailedDirectoryFlushIsUncertain(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{{op: "syncDir", err: os.ErrPermission, sticky: true}}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want the failed directory flush")
	}
	state := outbox.status()
	if state.Reservations != 1 || state.Uncertain != 1 {
		t.Fatalf("state = %+v, want one uncertain reservation", state)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy with an uncertain arming")
	}
	var current usageReservation
	payload, err := os.ReadFile(filepath.Join(dir, reservation))
	if err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if err := json.Unmarshal(payload, &current); err != nil {
		t.Fatalf("parse the reservation: %v", err)
	}
	if current.State != reservationStateReserved {
		t.Fatalf("reservation state = %q, want %q: the armed rewrite must not start", current.State, reservationStateReserved)
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arming-intent marker is not on the disk: %v", err)
	}
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// The arm-intent veto survives the exact multi-failure case: the armed rename
// happened, the diagnostic failed marker could not be written, and the
// reservation could not be rewritten to uncertain. The attempt remains an
// operator-visible uncertainty and never becomes a usage event.
func TestAnUnconfirmedArmingSurvivesFailedRecoveryWrites(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		// The intent marker is durable. The armed rewrite renames, then its
		// directory flush fails.
		{op: "syncDir", err: os.ErrPermission, skip: 1},
		// The diagnostic marker write fails before its rename.
		{op: "write", targetPrefix: armFailedPrefix, err: os.ErrPermission, sticky: true},
		// The armed rewrite passes; the uncertain rewrite fails before rename.
		{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, skip: 1, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want the combined filesystem failure")
	}
	state := outbox.status()
	if state.Reservations != 1 || state.Uncertain != 1 || state.Pending != 0 {
		t.Fatalf("state = %+v, want one uncertain reservation and no event", state)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy with an unconfirmed arming")
	}
	var current usageReservation
	payload, err := os.ReadFile(filepath.Join(dir, reservation))
	if err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if err := json.Unmarshal(payload, &current); err != nil {
		t.Fatalf("parse the reservation: %v", err)
	}
	if current.State != reservationStateArmed {
		t.Fatalf("reservation state = %q, want the surviving armed content", current.State)
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arm-intent veto is not on the disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, armFailedNameOfReservation(reservation))); !os.IsNotExist(err) {
		t.Fatalf("the failed marker unexpectedly exists: %v", err)
	}

	for i := 0; i < 2; i++ {
		reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
		if err != nil {
			t.Fatalf("reopen %d: %v", i+1, err)
		}
		recovered := reopened.status()
		if recovered.Reservations != 1 || recovered.Uncertain != 1 || recovered.Pending != 0 {
			t.Fatalf("reopen %d state = %+v, want the same uncertainty", i+1, recovered)
		}
		if recovered.Healthy {
			t.Fatalf("reopen %d is healthy, want an operator-visible uncertainty", i+1)
		}
		if events := reopened.events(); len(events) != 0 {
			t.Fatalf("reopen %d events = %d, want none", i+1, len(events))
		}
	}
}

// If the intent marker cannot be written before its rename, arming never
// starts. The reservation remains unarmed and recovery produces no usage.
func TestAnArmingIntentThatCannotBeWrittenNeverArms(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{{op: "write", targetPrefix: armIntentPrefix, err: os.ErrPermission, sticky: true}}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success without a durable intent marker")
	}
	var current usageReservation
	payload, err := os.ReadFile(filepath.Join(dir, reservation))
	if err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if err := json.Unmarshal(payload, &current); err != nil {
		t.Fatalf("parse the reservation: %v", err)
	}
	if current.State != reservationStateReserved {
		t.Fatalf("reservation state = %q, want reserved", current.State)
	}
	fs.rules = nil
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// An uncertain rewrite that fails before its rename still leaves the durable
// intent veto, so recovery cannot promote the armed content.
func TestAnUncertainRewriteBeforeRenameLeavesTheVeto(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		{op: "syncDir", err: os.ErrPermission, skip: 1},
		{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, skip: 1, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want uncertainty")
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arm-intent veto is not on the disk: %v", err)
	}
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// An uncertain rewrite that renames but cannot flush its directory is still
// protected by the pre-existing intent marker.
func TestAnUncertainRewriteAfterRenameLeavesTheVeto(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{{op: "syncDir", err: os.ErrPermission, skip: 1, sticky: true}}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want uncertainty")
	}
	var current usageReservation
	payload, err := os.ReadFile(filepath.Join(dir, reservation))
	if err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if err := json.Unmarshal(payload, &current); err != nil {
		t.Fatalf("parse the reservation: %v", err)
	}
	if current.State != reservationStateUncertain {
		t.Fatalf("reservation state = %q, want uncertain", current.State)
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arm-intent veto is not on the disk: %v", err)
	}
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// The armed reservation is not a confirmed dispatch until the intent veto is
// removed durably. A failed removal keeps the reservation uncertain.
func TestAnArmingIntentThatCannotBeRemovedStaysUncertain(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{{op: "remove", targetPrefix: armIntentPrefix, err: os.ErrPermission, sticky: true}}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want the failed intent removal")
	}
	if _, err := os.Stat(filepath.Join(dir, armIntentNameOfReservation(reservation))); err != nil {
		t.Fatalf("the arm-intent veto is not on the disk: %v", err)
	}
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// The intent unlink is not the confirmation. If its directory flush fails and
// every later diagnostic write also fails, the disk can contain only an armed
// reservation. Recovery must keep it uncertain because no arm-confirmed marker
// was ever written.
func TestAnArmingWithoutConfirmationStaysUncertainAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		// Intent write and armed write flush. The intent unlink is visible,
		// but the following directory flush fails.
		{op: "syncDir", err: os.ErrPermission, skip: 2},
		// Diagnostic and uncertain rewrites fail before their renames.
		{op: "write", targetPrefix: armFailedPrefix, err: os.ErrPermission, sticky: true},
		{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, skip: 1, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want the failed intent flush")
	}
	assertFileMissing(t, filepath.Join(dir, armIntentNameOfReservation(reservation)))
	assertFileMissing(t, filepath.Join(dir, armConfirmedNameOfReservation(reservation)))
	assertFileMissing(t, filepath.Join(dir, armFailedNameOfReservation(reservation)))
	var current usageReservation
	payload, err := os.ReadFile(filepath.Join(dir, reservation))
	if err != nil {
		t.Fatalf("read the reservation: %v", err)
	}
	if err := json.Unmarshal(payload, &current); err != nil {
		t.Fatalf("parse the reservation: %v", err)
	}
	if current.State != reservationStateArmed {
		t.Fatalf("reservation state = %q, want the surviving armed content", current.State)
	}
	for i := 0; i < 2; i++ {
		reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
		if err != nil {
			t.Fatalf("reopen %d: %v", i+1, err)
		}
		state := reopened.status()
		if state.Reservations != 1 || state.Uncertain != 1 || state.Pending != 0 {
			t.Fatalf("reopen %d state = %+v, want the unresolved reservation", i+1, state)
		}
		if state.Healthy {
			t.Fatalf("reopen %d is healthy, want operator intervention", i+1)
		}
		if events := reopened.events(); len(events) != 0 {
			t.Fatalf("reopen %d events = %d, want none", i+1, len(events))
		}
		if _, err := os.Stat(filepath.Join(dir, reservation)); err != nil {
			t.Fatalf("reopen %d lost the reservation: %v", i+1, err)
		}
		assertFileMissing(t, filepath.Join(dir, armIntentNameOfReservation(reservation)))
		assertFileMissing(t, filepath.Join(dir, armConfirmedNameOfReservation(reservation)))
		assertFileMissing(t, filepath.Join(dir, armFailedNameOfReservation(reservation)))
	}
}

// A failed release marker leaves the reservation protected. The reservation
// stays in the runtime state and on the disk, and the next release can finish
// without turning the attempt into a usage event.
func TestAFailedReleaseMarkerKeepsTheUncertainReservation(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		{op: "syncDir", err: os.ErrPermission, sticky: true},
		{op: "write", targetPrefix: releasedPrefix, err: os.ErrPermission, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	if err := outbox.arm(reservation); err == nil {
		t.Fatal("arm reported success, want the failed directory flush")
	}
	if err := outbox.release(reservation); err == nil {
		t.Fatal("release reported success, want the failed release marker")
	}
	state := outbox.status()
	if state.Reservations != 1 || state.Uncertain != 1 {
		t.Fatalf("state = %+v, want the uncertain reservation to remain", state)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); err != nil {
		t.Fatalf("the reservation is not on the disk: %v", err)
	}
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// The release marker can be durable while the removal of the reservation
// fails. The marker is what lets recovery drop the reservation instead of
// promoting it.
func TestAReleaseWithAFailedRemovalKeepsTheMarker(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	fs.rules = []*faultRule{{op: "remove", target: reservation, err: os.ErrPermission, sticky: true}}
	if err := outbox.release(reservation); err == nil {
		t.Fatal("release reported success, want the failed removal")
	}
	if state := outbox.status(); state.Reservations != 1 {
		t.Fatalf("reservations = %d, want the reservation that remains on the disk", state.Reservations)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); err != nil {
		t.Fatalf("the reservation is not on the disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, releasedNameOfReservation(reservation))); err != nil {
		t.Fatalf("the release marker is not on the disk: %v", err)
	}
	fs.rules = nil
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// A failed directory flush after the removal leaves the release marker as the
// durable proof. Recovery may see the reservation again, but the marker drops
// it without producing an event.
func TestAReleaseWithAFailedDirectoryFlushIsNotAmbiguous(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fs.armed = true
	// The release marker write flushes the directory first. The removal then
	// flushes it again, and that second flush is the one that fails.
	fs.rules = []*faultRule{{op: "syncDir", err: os.ErrPermission, skip: 1}}
	if err := outbox.release(reservation); err == nil {
		t.Fatal("release reported success, want the failed directory flush")
	}
	if _, err := os.Stat(filepath.Join(dir, releasedNameOfReservation(reservation))); err != nil {
		t.Fatalf("the release marker is not on the disk: %v", err)
	}
	fs.rules = nil
	assertNoUsageEventAfterReopen(t, dir, fs)
}

// Every file state a failed arming can leave behind is resolved without a
// usage event. The marker is what distinguishes an armed file that survived a
// failed transition from an attempt that may have reached a provider.
func TestEveryFailedArmingFileStateRecoversWithoutAnEvent(t *testing.T) {
	attempt := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"}
	reservation := usageReservation{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m",
		At: "2026-12-12T00:00:00Z",
	}
	cases := []struct {
		name        string
		reservation string
		marker      *armFailedMarker
		released    *releasedMarker
		wantUsage   bool
	}{
		{name: "reserved", reservation: reservationStateReserved},
		{name: "armed with failed marker", reservation: reservationStateArmed, marker: &armFailedMarker{ReservedAt: reservation.At}},
		{name: "uncertain", reservation: reservationStateUncertain},
		{name: "released marker", reservation: reservationStateArmed, released: &releasedMarker{ReservedAt: reservation.At}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if testCase.reservation != "" {
				current := reservation
				current.State = testCase.reservation
				writeRecord(t, dir, reservationFileName(attempt), current)
			}
			if testCase.marker != nil {
				writeRecord(t, dir, armFailedNameOfReservation(reservationFileName(attempt)), testCase.marker)
			}
			if testCase.released != nil {
				writeRecord(t, dir, releasedNameOfReservation(reservationFileName(attempt)), testCase.released)
			}
			reopened, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			if got := len(reopened.events()); got != 0 {
				t.Fatalf("events = %d, want no usage event", got)
			}
			if reopened.status().Pending != 0 {
				t.Fatalf("pending = %d, want 0", reopened.status().Pending)
			}
		})
	}
}

// A marker that exists but cannot be read is not proof that the attempt was
// dispatched. Recovery keeps the reservation uncertain instead of promoting
// an armed file that the marker may have protected.
func TestAnUnreadableFailedArmMarkerKeepsTheReservationUncertain(t *testing.T) {
	dir := t.TempDir()
	attempt := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"}
	reservation := usageReservation{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m",
		At: "2026-12-12T00:00:00Z", State: reservationStateArmed,
	}
	writeRecord(t, dir, reservationFileName(attempt), reservation)
	marker := armFailedNameOfReservation(reservationFileName(attempt))
	writeRecord(t, dir, marker, armFailedMarker{ReservedAt: reservation.At})
	fs := &faultFS{rules: []*faultRule{{op: "readFile", target: marker, err: os.ErrPermission, sticky: true}}}
	fs.armed = true
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 {
		t.Fatalf("state = %+v, want one uncertain reservation and no event", state)
	}
	if events := outbox.events(); len(events) != 0 {
		t.Fatalf("events = %d, want none", len(events))
	}
}

// Once arming is confirmed, cleanup leftovers do not undo it. The confirmed
// fact has priority over the older intent and diagnostic markers.
func TestConfirmedArmingWinsOverOldMarkers(t *testing.T) {
	dir := t.TempDir()
	attempt := usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"}
	reservation := usageReservation{
		RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m",
		At: "2026-12-12T00:00:00Z", State: reservationStateArmed,
	}
	writeRecord(t, dir, reservationFileName(attempt), reservation)
	writeRecord(t, dir, armIntentNameOfReservation(reservationFileName(attempt)), armIntentMarker{ReservedAt: reservation.At})
	writeRecord(t, dir, armFailedNameOfReservation(reservationFileName(attempt)), armFailedMarker{ReservedAt: reservation.At})
	writeRecord(t, dir, armConfirmedNameOfReservation(reservationFileName(attempt)), armConfirmedMarker{ReservedAt: reservation.At})
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Pending != 1 || state.Reservations != 0 || state.Uncertain != 0 {
		t.Fatalf("state = %+v, want one recovered event and no uncertain reservation", state)
	}
	events := reopened.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse event: %v", err)
	}
	if event.Outcome != outcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q", event.Outcome, outcomeAmbiguous)
	}
}

// A quarantine that cannot rename the source file must leave the source in
// the accounting. The file is still on the disk, so forgetting it would let
// the spool grow past its bound and would hide a record from the operator.
func TestAFailedQuarantineKeepsTheSourceRecordAccounted(t *testing.T) {
	cases := []struct {
		name      string
		file      string
		wantState func(outboxStatus) int
	}{
		{
			name: "event",
			file: eventFileName(usageEvent{RequestID: "req-1", Attempt: 1}),
			wantState: func(state outboxStatus) int {
				return state.Pending
			},
		},
		{
			name: "dead letter",
			file: deadFileName(eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})),
			wantState: func(state outboxStatus) int {
				return state.DeadLetter
			},
		},
		{
			name: "reservation",
			file: reservationFileName(usageEvent{RequestID: "req-1", Attempt: 1}),
			wantState: func(state outboxStatus) int {
				return state.Reservations
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			payload := []byte("{not a record")
			if err := os.WriteFile(filepath.Join(dir, testCase.file), payload, 0o600); err != nil {
				t.Fatalf("write the source record: %v", err)
			}
			fs := &faultFS{rules: []*faultRule{{op: "rename", targetPrefix: corruptPrefix, err: os.ErrPermission, sticky: true}}}
			fs.armed = true
			outbox, err := openUsageOutboxWithFS(dir, 1, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if got := testCase.wantState(state); got != 1 {
				t.Fatalf("source records = %d, want 1", got)
			}
			if state.Corrupt != 0 {
				t.Fatalf("corrupt = %d, want 0: the rename failed", state.Corrupt)
			}
			if state.Bytes != int64(len(payload)) {
				t.Fatalf("bytes = %d, want %d", state.Bytes, len(payload))
			}
			if outbox.eventCount() != 1 {
				t.Fatalf("eventCount = %d, want 1", outbox.eventCount())
			}
			if state.Healthy {
				t.Fatal("the spool is healthy after a failed quarantine")
			}
			if _, err := os.Stat(filepath.Join(dir, testCase.file)); err != nil {
				t.Fatalf("the source record is not on the disk: %v", err)
			}
			if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1, Outcome: outcomeSuccess}); err == nil {
				t.Fatal("the full spool accepted another event after a failed quarantine")
			}
			if _, err := outbox.reserve(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
				t.Fatal("the full spool accepted another reservation after a failed quarantine")
			}

			// The same file is still there after a restart with the broken
			// file system: the accounting is rebuilt from the disk, not from a
			// forgotten in-memory entry.
			reopenedBroken, err := openUsageOutboxWithFS(dir, 1, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen with the broken file system: %v", err)
			}
			if got := testCase.wantState(reopenedBroken.status()); got != 1 || reopenedBroken.eventCount() != 1 {
				t.Fatalf("state after reopen = %+v, eventCount = %d, want the source record", reopenedBroken.status(), reopenedBroken.eventCount())
			}

			fs.rules = nil
			reopened, err := openUsageOutboxWithFS(dir, 1, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state = reopened.status()
			// The state of the spool is on the disk as well, and the accounting
			// of the bytes covers every file of the directory: the record that
			// was kept and the files of the state of the spool alike.
			want := sizeOfTheDirectory(t, dir)
			if state.Corrupt != 1 || state.Bytes != want {
				t.Fatalf("state = %+v, want one quarantined record of %d bytes", state, want)
			}
			if state.Pending != 0 || state.DeadLetter != 0 || state.Reservations != 0 {
				t.Fatalf("state = %+v, want the original state to be replaced by corrupt", state)
			}
			if events := reopened.events(); len(events) != 0 {
				t.Fatalf("events = %d, want none: the corrupt record is not delivered", len(events))
			}
		})
	}
}

// A write that breaks in the middle leaves half of the record in the
// temporary file. Half of a record is not a record: it is never delivered,
// and the spool does not hold it as an event.
func TestAPartialWriteIsNeverDelivered(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{op: "write", err: os.ErrPermission, partial: true}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	fs.armed = true
	if _, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1}); err == nil {
		t.Fatal("the reservation reported success, want the failure of the write")
	}
	if records := recordNames(spoolFiles(t, dir)); len(records) != 0 {
		t.Fatalf("the disk holds %v, want no record: half of a record is not a record", records)
	}
	if events := outbox.events(); len(events) != 0 {
		t.Fatalf("events = %d, want none: half of a record is never delivered", len(events))
	}
	if state := outbox.status(); state.Healthy {
		t.Fatal("the spool is healthy after a partial write")
	}
	// The gateway restarts: half of a record is still not a record.
	reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if events := reopened.events(); len(events) != 0 {
		t.Fatalf("events = %d after the restart, want none", len(events))
	}
}

// The half of a record that could not be removed stays on the disk. It is
// counted as an unfinished operation and it keeps the spool unhealthy, and
// the recovery of the next run removes it. It is never delivered.
func TestTheHalfRecordThatCouldNotBeRemovedIsNotDelivered(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{partial: true, rules: []*faultRule{
		{op: "write", err: os.ErrPermission, sticky: true},
		{op: "remove", targetPrefix: tempPrefix, err: os.ErrPermission, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	fs.armed = true
	if _, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1}); err == nil {
		t.Fatal("the reservation reported success, want the failure of the write")
	}
	state := outbox.status()
	if state.Bytes == 0 || state.Healthy {
		t.Fatalf("state = %+v files=%v, want the half record counted and an unhealthy spool", state, spoolFiles(t, dir))
	}
	if events := outbox.events(); len(events) != 0 {
		t.Fatalf("events = %d, want none: half of a record is never delivered", len(events))
	}
	// The gateway restarts with a file system that works: the half record is
	// removed by the recovery and it was never an event.
	fs.rules = nil
	reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state = reopened.status()
	if state.Bytes != 0 {
		t.Fatalf("bytes = %d after the recovery, want 0", state.Bytes)
	}
	if events := reopened.events(); len(events) != 0 {
		t.Fatalf("events = %d after the recovery, want none", len(events))
	}
}

// A temporary file that cannot be removed remains part of the measured spool
// size and keeps the spool unhealthy across a restart.
func TestAnUnremovedTemporaryFileIsCounted(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		{op: "sync", targetPrefix: resvPrefix, err: os.ErrPermission, sticky: true},
		{op: "remove", targetPrefix: tempPrefix, err: os.ErrPermission, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	fs.armed = true
	if _, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1}); err == nil {
		t.Fatal("reserve reported success, want the write failure")
	}
	state := outbox.status()
	if state.Bytes == 0 || state.Healthy {
		t.Fatalf("state = %+v files=%v, want the temporary bytes and an unhealthy spool", state, spoolFiles(t, dir))
	}
	reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state = reopened.status()
	if state.Bytes == 0 || state.Healthy {
		t.Fatalf("reopened state = %+v, want the temporary file counted and unhealthy", state)
	}
	fs.rules = nil
	reopened, err = openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen after repair: %v", err)
	}
	if state := reopened.status(); state.Bytes != 0 {
		t.Fatalf("bytes = %d after temp recovery, want 0", state.Bytes)
	}
}

// Service markers occupy space in the spool and therefore count against the
// byte bound even when they are not events.
func TestServiceMarkersCountAgainstTheByteBound(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 8; i++ {
		name := filepath.Join(dir, fmt.Sprintf("service-marker-%d", i))
		if err := os.WriteFile(name, make([]byte, 100), 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
	}
	outbox, err := openUsageOutbox(dir, 10, 512)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if state := outbox.status(); state.Bytes < 800 {
		t.Fatalf("state = %+v, want all markers counted", state)
	}
	if _, err := outbox.reserve(usageEvent{RequestID: "req-new", Attempt: 1}); err == nil {
		t.Fatal("the over-size marker spool accepted a reservation")
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-new", Attempt: 1}); err == nil {
		t.Fatal("the over-size marker spool accepted an event")
	}
}

func assertNoUsageEventAfterReopen(t *testing.T, dir string, fs *faultFS) {
	t.Helper()
	reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if got := len(reopened.events()); got != 0 {
		t.Fatalf("events = %d, want no usage event", got)
	}
	if reopened.status().Pending != 0 {
		t.Fatalf("pending = %d, want 0: recovery created a usage event", reopened.status().Pending)
	}
}

func assertFileMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists or could not be checked: %v", filepath.Base(path), err)
	}
}

// sizeOfTheDirectory is the size of every file of the directory. The
// accounting of the bytes of the spool covers the whole directory, so a
// test that asserts the accounting does not have to know which files are
// in it.
func sizeOfTheDirectory(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("measure the directory %s: %v", dir, err)
	}
	return total
}

// orderedFS is a file system that orders the writes of the state file: the
// first write of the state waits for the test, and the writes that come
// after it pass.
//
// The order is the point of the test: a publication of the state that is
// not serialized with the other publications writes the state it read
// before it waited, and the state that is on the disk at the end is the
// older one. The test opens the gate at the moment it chooses, so the
// order of the two publications is the order of the test and not the order
// of the scheduler.
type orderedFS struct {
	osOutboxFS
	mu      sync.Mutex
	armed   bool
	blocked bool
	// waiting is closed when a write of the state waits for the test.
	waiting chan struct{}
	// release is closed by the test to let the waiting write pass.
	release chan struct{}
}

// arm lets the first write of the state file wait for the test.
func (f *orderedFS) arm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = true
}

// wait blocks the write of the state file when it is the first one and the
// test armed the file system. The write that waits tells the test that it
// waits.
func (f *orderedFS) wait(target string) {
	f.mu.Lock()
	first := f.armed && !f.blocked && target == "status_json"
	if first {
		f.blocked = true
	}
	f.mu.Unlock()
	if !first {
		return
	}
	close(f.waiting)
	<-f.release
}

func (f *orderedFS) createTemp(dir, pattern string) (outboxFile, error) {
	file, err := f.osOutboxFS.createTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	target := strings.TrimSuffix(strings.TrimPrefix(pattern, tempPrefix), "-*")
	return &orderedFile{outboxFile: file, owner: f, target: target}, nil
}

// orderedFile is a file whose write waits for the test when the write is
// the one the test ordered.
type orderedFile struct {
	outboxFile
	owner  *orderedFS
	target string
}

func (f *orderedFile) Write(payload []byte) (int, error) {
	f.owner.wait(f.target)
	return f.outboxFile.Write(payload)
}

// waitForRefusals waits until the spool counts the given number of
// refusals. The wait has a deadline: a state that does not come is a
// failure of the test and not a wait that never ends.
func waitForRefusals(t *testing.T, outbox *usageOutbox, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		outbox.mu.Lock()
		refused := outbox.refused
		outbox.mu.Unlock()
		if refused >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the spool counted %d refusals, want %d", refused, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitForPublishedRefusals waits until the state file of the spool carries
// the given number of refusals and answers whether it did. The deadline
// ends the wait: the state that does not come is the answer of the test,
// because the publications of the state are serialized.
func waitForPublishedRefusals(t *testing.T, dir string, want int) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, statusName))
		if err == nil {
			var saved struct {
				Refused int `json:"refused"`
			}
			if json.Unmarshal(raw, &saved) == nil && saved.Refused >= want {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// readStateOfTheSpool reads the state file of the spool.
func readStateOfTheSpool(t *testing.T, dir string) outboxStatus {
	t.Helper()
	raw := readFileOfTheSpool(t, filepath.Join(dir, statusName))
	var state outboxStatus
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatalf("the state of the spool is not JSON: %v", err)
	}
	return state
}

// readFileOfTheSpool reads a file of the spool.
func readFileOfTheSpool(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	return string(raw)
}

// Two refusals that happen at the same time must not lose one of them: the
// state file carries the count of the refusals, and the count that the
// gateway restores after a restart is the count of the usage events that
// were lost.
//
// The test proves the loss and not the absence of a panic: the first
// publication is held at the gate of the file system with its state in
// hand, the second publication writes the state of the spool while the
// first one waits, and the first publication is then allowed to write. A
// publication that is not serialized writes the state it read before it
// waited, and the count of the refusals on the disk is the smaller one.
func TestTwoRefusalsAtTheSameTimeDoNotLoseARefusal(t *testing.T) {
	dir := t.TempDir()
	fs := &orderedFS{
		waiting: make(chan struct{}),
		release: make(chan struct{}),
	}
	outbox, err := openUsageOutboxWithFS(dir, 1, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	fs.arm()

	// The first refusal publishes the state of the spool, and the write of
	// the state file waits for the test with the state of the first refusal
	// in hand.
	first := make(chan error, 1)
	go func() {
		_, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1})
		first <- err
	}()
	select {
	case <-fs.waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the first publication of the state did not reach the file system")
	}

	// The second refusal happens while the first publication waits.
	second := make(chan error, 1)
	go func() {
		_, err := outbox.store(usageEvent{RequestID: "req-3", Attempt: 1})
		second <- err
	}()
	waitForRefusals(t, outbox, 2)

	// The state of the spool is written while the first publication waits,
	// when the publications are not serialized. The state file carries the
	// second refusal then, and the first publication overwrites it with the
	// state it read before it waited.
	published := waitForPublishedRefusals(t, dir, 2)
	close(fs.release)
	<-first
	<-second

	// The state file carries both refusals.
	saved := readStateOfTheSpool(t, dir)
	if saved.Refused != 2 {
		if published {
			t.Fatalf("the state of the spool carries %d refusals, want the two of them: the publication that waited wrote the state it read before it waited, and the newer state was lost", saved.Refused)
		}
		t.Fatalf("the state of the spool carries %d refusals, want the two of them", saved.Refused)
	}
	if saved.Healthy {
		t.Fatal("the state of the spool is healthy with two refusals: a usage event was lost")
	}
	if saved.Reason != reasonMaxEvents {
		t.Fatalf("reason = %q, want %q", saved.Reason, reasonMaxEvents)
	}
	// The metrics of the spool carry the same state as the state file: they
	// are written from the same state.
	metrics := readFileOfTheSpool(t, filepath.Join(dir, metricsName))
	if !strings.Contains(metrics, "usage_outbox_healthy 0") {
		t.Fatalf("the metrics of the spool do not carry the state of the state file:\n%s", metrics)
	}

	// The gateway restarts: the count of the refusals survives it.
	reopened, err := openUsageOutboxWithFS(dir, 1, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Refused != 2 {
		t.Fatalf("the spool restored %d refusals, want the two of them", state.Refused)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy after the restart with two refusals: a usage event was lost")
	}
	if state.Reason != reasonMaxEvents {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxEvents)
	}
}

// A state file that cannot be read is not the state of the spool. The count
// of the refusals cannot be restored from it, and the spool says so instead
// of publishing a healthy state over the evidence of a lost usage event.
func TestADamagedStateFileDoesNotMakeTheSpoolHealthy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, statusName), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write the damaged state: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.Healthy {
		t.Fatal("the spool is healthy with a damaged state file: the history of the refusals is unknown")
	}
	if state.RecoveryErrors == 0 {
		t.Fatalf("state = %+v, want the damaged state file to be an error of the recovery", state)
	}
	if state.Reason != reasonRecoveryError {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonRecoveryError)
	}
}

// A state file that does not carry the count of the refusals is incomplete.
// The spool does not take the missing count for a zero: the history of the
// refusals is not known, and the spool says so.
func TestAnIncompleteStateFileDoesNotMakeTheSpoolHealthy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, statusName), []byte(`{"healthy":true}`), 0o600); err != nil {
		t.Fatalf("write the incomplete state: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.Healthy {
		t.Fatal("the spool is healthy with an incomplete state file: the history of the refusals is unknown")
	}
	if state.RecoveryErrors == 0 {
		t.Fatalf("state = %+v, want the incomplete state file to be an error of the recovery", state)
	}
}

// A state file that could not be written leaves no healthy state behind: the
// old file is removed and the marker of the failed write is what the health
// check reads. A gateway that cannot write its state is not healthy, and the
// restart of the gateway says so as well.
func TestAFailedWriteOfTheStateLeavesNoHealthyStateBehind(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	// The write of the state breaks, the write of the marker does not: the
	// marker is the signal the health check reads.
	fs := &faultFS{op: "write", target: "status_json", err: os.ErrPermission}
	broken, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox on the broken file system: %v", err)
	}
	fs.armed = true
	if err := broken.writeStatus(); err == nil {
		t.Fatal("the write of the state reported success, want the error of the file system")
	}
	assertFileMissing(t, filepath.Join(dir, statusName))
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); err != nil {
		t.Fatalf("the marker of the failed write is not on the disk: %v", err)
	}

	// The gateway restarts: the state of the spool could not be written
	// before the restart, so the history of the refusals is not known and the
	// spool does not claim to be healthy.
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Healthy {
		t.Fatal("the spool is healthy after a failed write of the state")
	}
	if state.RecoveryErrors == 0 {
		t.Fatalf("state = %+v, want the failed write of the state to be an error of the recovery", state)
	}
}

// The count of the refusals is on the disk before the gateway does anything
// else: a gateway that dies right after the refusal must not lose the count
// of the lost event.
func TestTheCountOfTheRefusalsIsOnTheDiskRightAfterTheRefusal(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the full spool accepted another event")
	}
	raw, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read the state of the spool: %v", err)
	}
	var saved struct {
		Refused int `json:"refused"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("parse the state of the spool: %v", err)
	}
	if saved.Refused != 1 {
		t.Fatalf("the state of the spool holds %d refusals, want one", saved.Refused)
	}
}

// legacyStatusPayload is the state file of a version of the gateway that
// did not know the history of the refusals. It is written here as it was
// written on the disk of a running deployment, so the compatibility of the
// upgrade is proved against the bytes of the old version and not against
// the struct of the new one.
const legacyStatusPayload = `{"healthy":true,"pending":0,"delivered":3,"dead_letter":0,` +
	`"corrupt":0,"reservations":0,"uncertain":0,"bytes":128,"storage_errors":0,` +
	`"recovery_errors":0,"last_error":"","last_delivery_at":"2026-01-01T00:00:00Z",` +
	`"updated_at":"2026-01-01T00:00:00Z","updated_at_unix":1767225600,` +
	`"dead_letter_reasons":null}`

// writeStatusFile writes a state file of the spool as it is on the disk.
func writeStatusFile(t *testing.T, dir string, payload string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, statusName), []byte(payload), 0o600); err != nil {
		t.Fatalf("write the state of the spool: %v", err)
	}
}

// The state file of a version of the gateway that did not know the history
// of the refusals is the state of the spool, and not a damaged file: the
// upgrade of the gateway reads it and goes on. A spool that refuses a record
// after the upgrade counts it from the start.
func TestLegacyStatusWithoutRefusalFieldsIsRestored(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, legacyStatusPayload)
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the state file of the old version to be read and not to be an error of the recovery", state)
	}
	if state.Refused != 0 {
		t.Fatalf("state = %+v, want the history of the refusals to start with the new version", state)
	}
	if state.RefusedReason != "" {
		t.Fatalf("state = %+v, want no code of a refusal without a refusal", state)
	}
	if !state.Healthy {
		t.Fatalf("state = %+v, want the spool of an upgraded deployment to be healthy", state)
	}
	// The spool keeps working after the upgrade.
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store after the upgrade: %v", err)
	}
	// A refusal after the upgrade is counted from the start and is not lost.
	full, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open the full outbox: %v", err)
	}
	if _, err := full.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the full spool accepted another event")
	}
	state = full.status()
	if state.Refused != 1 {
		t.Fatalf("state = %+v, want the refusal after the upgrade to be counted", state)
	}
}

// The state file of the old version becomes the state of the new version:
// the file carries the count of the refusals from now on, and the restart
// of the gateway reads it without an error of the recovery.
func TestTheLegacyStatusBecomesTheStateOfTheNewVersion(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, legacyStatusPayload)
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read the state of the spool: %v", err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("parse the state of the spool: %v", err)
	}
	if _, ok := saved["refused"]; !ok {
		t.Fatalf("the state of the spool does not carry the count of the refusals: %s", raw)
	}
	if _, ok := saved["refused_reason"]; !ok {
		t.Fatalf("the state of the spool does not carry the code of a refusal: %s", raw)
	}
	// The gateway restarts: the state of the new version is read, and it is
	// not an error of the recovery.
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the state of the new version to be read without an error of the recovery", state)
	}
	if state.Refused != 0 || state.RefusedReason != "" {
		t.Fatalf("state = %+v, want the history of the refusals to start with the new version", state)
	}
	if !state.Healthy {
		t.Fatalf("state = %+v, want the spool to be healthy after the upgrade and the restart", state)
	}
}

// A state file that carries one of the two new fields is not the state of a
// spool of any version: the history of the refusals is half known, and half
// known is not known. The spool says so instead of taking the missing half
// for a zero.
func TestPartiallyMigratedStatusIsRejected(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "the count without the code",
			payload: `{"healthy":true,"pending":0,"delivered":3,"dead_letter":0,"corrupt":0,"reservations":0,"uncertain":0,"bytes":128,"storage_errors":0,"recovery_errors":0,"last_error":"","last_delivery_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","updated_at_unix":1767225600,"dead_letter_reasons":null,"refused":3}`,
		},
		{
			name:    "the code without the count",
			payload: `{"healthy":true,"pending":0,"delivered":3,"dead_letter":0,"corrupt":0,"reservations":0,"uncertain":0,"bytes":128,"storage_errors":0,"recovery_errors":0,"last_error":"","last_delivery_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","updated_at_unix":1767225600,"dead_letter_reasons":null,"refused_reason":"max_events"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeStatusFile(t, dir, testCase.payload)
			outbox, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if state.Healthy {
				t.Fatalf("state = %+v, want a half known history of the refusals to be an error of the recovery", state)
			}
			if state.RecoveryErrors == 0 {
				t.Fatalf("state = %+v, want a half known history of the refusals to be an error of the recovery", state)
			}
			if state.Reason != reasonRecoveryError {
				t.Fatalf("reason = %q, want %q", state.Reason, reasonRecoveryError)
			}
			if state.Refused != 0 || state.RefusedReason != "" {
				t.Fatalf("state = %+v, want no history of the refusals to be invented", state)
			}
		})
	}
}

// The state file of the new version carries the history of the refusals,
// and the restart of the gateway reads it: the count and the code of the
// bound are the ones the previous run wrote.
func TestNewStatusRestoresRefusalHistory(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, `{"healthy":false,"pending":0,"delivered":3,"dead_letter":0,`+
		`"corrupt":0,"reservations":0,"uncertain":0,"bytes":128,"storage_errors":0,`+
		`"recovery_errors":0,"last_error":"","last_delivery_at":"2026-01-01T00:00:00Z",`+
		`"updated_at":"2026-01-01T00:00:00Z","updated_at_unix":1767225600,`+
		`"dead_letter_reasons":null,"refused":2,"refused_reason":"max_bytes","reason":"max_bytes"}`)
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.Refused != 2 {
		t.Fatalf("state = %+v, want the two refusals of the previous run", state)
	}
	if state.RefusedReason != reasonMaxBytes {
		t.Fatalf("state = %+v, want the code of the bound that refused the records", state)
	}
	if state.Healthy {
		t.Fatalf("state = %+v, want the spool with a lost usage event to be unhealthy", state)
	}
	if state.Reason != reasonMaxBytes {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxBytes)
	}
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the state of the new version to be read without an error of the recovery", state)
	}
}

// A state file that carries a value that is not a count and not a code is a
// damaged file: the evidence of a lost usage event is never counted as
// nothing because the file that carries it is broken.
func TestADamagedCountOfTheRefusalsIsNotAZero(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "the count is null",
			payload: `{"refused":null,"refused_reason":"max_events"}`,
		},
		{
			name:    "the count is a text",
			payload: `{"refused":"3","refused_reason":"max_events"}`,
		},
		{
			name:    "the count is negative",
			payload: `{"refused":-1,"refused_reason":"max_events"}`,
		},
		{
			name:    "the code is null",
			payload: `{"refused":3,"refused_reason":null}`,
		},
		{
			name:    "the code is a number",
			payload: `{"refused":3,"refused_reason":7}`,
		},
		{
			name:    "the code of a refusal without a refusal",
			payload: `{"refused":0,"refused_reason":"max_events"}`,
		},
		{
			name:    "the code of the bound is unknown",
			payload: `{"refused":3,"refused_reason":"max_records"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeStatusFile(t, dir, testCase.payload)
			outbox, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if state.Healthy {
				t.Fatalf("state = %+v, want a damaged count of the refusals to be an error of the recovery", state)
			}
			if state.RecoveryErrors == 0 {
				t.Fatalf("state = %+v, want a damaged count of the refusals to be an error of the recovery", state)
			}
			if testCase.name != "the code of the bound is unknown" && (state.Refused != 0 || state.RefusedReason != "") {
				t.Fatalf("state = %+v, want no history of the refusals to be invented", state)
			}
		})
	}
}

// The state file of the old version carries the counters of the errors of
// the run that wrote it. Those counters belong to the run before the
// upgrade, and they are not the counters of this run: the upgrade of the
// gateway does not inherit the errors of a run that is over, and the spool
// of an upgraded deployment does not stay unhealthy because of them.
//
// The restore does not zero the counters of this run either: an error of the
// recovery stays an error of the recovery.
func TestLegacyStatusPreservesExistingErrors(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, `{"healthy":false,"pending":0,"delivered":3,"dead_letter":0,`+
		`"corrupt":0,"reservations":0,"uncertain":0,"bytes":128,"storage_errors":3,`+
		`"recovery_errors":2,"last_error":"the file system of the old run failed",`+
		`"last_delivery_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z",`+
		`"updated_at_unix":1767225600,"dead_letter_reasons":null}`)
	// A record the spool cannot read: the recovery of this run has an error
	// of its own, and the restore of the old state file does not zero it.
	name := eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})
	if err := os.WriteFile(filepath.Join(dir, name), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write the unreadable record: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the counters of the run before the upgrade not to be the counters of this run", state)
	}
	if state.Corrupt != 1 {
		t.Fatalf("state = %+v, want the unreadable record to be counted", state)
	}
	if state.StorageErrors != 1 {
		t.Fatalf("state = %+v, want the error of this run to stay an error of this run", state)
	}
	if state.Healthy {
		t.Fatalf("state = %+v, want the unreadable record to need an operator", state)
	}
}

// legacyStatusPayloadWith is the state file of the old version of the
// gateway with one field replaced by another value. It is used to write a
// file that carries the keys of the state of the spool and the wrong values
// in them.
func legacyStatusPayloadWith(overrides map[string]string) string {
	fields := []struct {
		name  string
		value string
	}{
		{"healthy", "true"},
		{"pending", "0"},
		{"delivered", "3"},
		{"dead_letter", "0"},
		{"corrupt", "0"},
		{"reservations", "0"},
		{"uncertain", "0"},
		{"bytes", "128"},
		{"storage_errors", "0"},
		{"recovery_errors", "0"},
		{"last_error", `""`},
		{"last_delivery_at", `"2026-01-01T00:00:00Z"`},
		{"updated_at", `"2026-01-01T00:00:00Z"`},
		{"updated_at_unix", "1767225600"},
		{"dead_letter_reasons", "null"},
	}
	for i := range fields {
		if value, ok := overrides[fields[i].name]; ok {
			fields[i].value = value
		}
	}
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		parts = append(parts, fmt.Sprintf("%q:%s", field.name, field.value))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// A state file of the old version of the gateway that carries a null in a
// mandatory field is a damaged file, not the state of an older version.
// The decoder of the standard library reads a null into a field of a struct
// and reports no error, so the check of the types is explicit here.
func TestADamagedLegacyStatusIsNotTheStateOfTheOldVersion(t *testing.T) {
	cases := []struct {
		name  string
		field string
		value string
	}{
		{"the health is null", "healthy", "null"},
		{"the count of the pending records is null", "pending", "null"},
		{"the count of the delivered records is null", "delivered", "null"},
		{"the count of the dead letters is null", "dead_letter", "null"},
		{"the count of the damaged records is null", "corrupt", "null"},
		{"the count of the reservations is null", "reservations", "null"},
		{"the count of the uncertain records is null", "uncertain", "null"},
		{"the size of the spool is null", "bytes", "null"},
		{"the count of the errors of the file system is null", "storage_errors", "null"},
		{"the count of the errors of the recovery is null", "recovery_errors", "null"},
		{"the last error is null", "last_error", "null"},
		{"the time of the last delivery is null", "last_delivery_at", "null"},
		{"the time of the update is null", "updated_at", "null"},
		{"the time of the update is null as a number", "updated_at_unix", "null"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeStatusFile(t, dir, legacyStatusPayloadWith(map[string]string{testCase.field: testCase.value}))
			outbox, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if state.RecoveryErrors == 0 {
				t.Fatalf("state = %+v, want a damaged state file to be an error of the recovery", state)
			}
			if state.Healthy {
				t.Fatalf("state = %+v, want a damaged state file not to make the spool healthy", state)
			}
			if state.Reason != reasonRecoveryError {
				t.Fatalf("reason = %q, want %q", state.Reason, reasonRecoveryError)
			}
		})
	}
}

// A state file of the old version of the gateway that carries a value of
// another type is a damaged file as well.
func TestALegacyStatusWithTheWrongTypesIsRejected(t *testing.T) {
	cases := []struct {
		name  string
		field string
		value string
	}{
		{"the health is a text", "healthy", `"yes"`},
		{"the health is a number", "healthy", "1"},
		{"the count of the pending records is a text", "pending", `"0"`},
		{"the count of the pending records is a float", "pending", "0.5"},
		{"the size of the spool is a text", "bytes", `"128"`},
		{"the last error is a number", "last_error", "7"},
		{"the time of the update is a number", "updated_at", "1767225600"},
		{"the list of the reasons of the dead letters is a text", "dead_letter_reasons", `"none"`},
		{"the list of the reasons of the dead letters holds a number", "dead_letter_reasons", `[1]`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeStatusFile(t, dir, legacyStatusPayloadWith(map[string]string{testCase.field: testCase.value}))
			outbox, err := openUsageOutbox(dir, 10, 1<<20)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			state := outbox.status()
			if state.RecoveryErrors == 0 {
				t.Fatalf("state = %+v, want a damaged state file to be an error of the recovery", state)
			}
			if state.Healthy {
				t.Fatalf("state = %+v, want a damaged state file not to make the spool healthy", state)
			}
			if state.Reason != reasonRecoveryError {
				t.Fatalf("reason = %q, want %q", state.Reason, reasonRecoveryError)
			}
		})
	}
}

// The list of the reasons of the dead letters is the one field the old
// version of the gateway wrote as a null: a null list is a list it wrote
// and not a damaged file.
func TestTheNullListOfTheReasonsOfTheDeadLettersIsAccepted(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, legacyStatusPayloadWith(map[string]string{"dead_letter_reasons": "null"}))
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the null list of the old version to be read and not to be an error of the recovery", state)
	}
	if !state.Healthy {
		t.Fatalf("state = %+v, want the spool of an upgraded deployment to be healthy", state)
	}
}

// The state file of the old version of the gateway is read as it was
// written on the disk of a running deployment: it is the state of the spool
// and not a damaged file.
func TestTheStateOfTheOldVersionIsAccepted(t *testing.T) {
	dir := t.TempDir()
	writeStatusFile(t, dir, legacyStatusPayload)
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.RecoveryErrors != 0 {
		t.Fatalf("state = %+v, want the state file of the old version to be read and not to be an error of the recovery", state)
	}
	if !state.Healthy {
		t.Fatalf("state = %+v, want the spool of an upgraded deployment to be healthy", state)
	}
}
