package quota_decision

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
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
	// skip is the number of the matching operations that pass before the
	// fault starts to fire. The arming of a reservation writes the same file
	// as the reservation, so the fault of the arming skips the write of the
	// reservation itself.
	skip int
	// matched counts the matching operations, and fired says that the fault
	// already fired.
	matched int
	fired   bool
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

func (f *faultFS) shouldFail(op string, target string) bool {
	if !f.armed || f.op != op || !f.matches(target) {
		return false
	}
	if f.matched < f.skip {
		f.matched++
		return false
	}
	if f.fired && !f.sticky {
		return false
	}
	f.fired = true
	return true
}

func (f *faultFS) createTemp(dir, pattern string) (outboxFile, error) {
	file, err := f.osOutboxFS.createTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	// The name of the temporary file carries the name of the record, so the
	// fault can break the write of one record and not the writes of the
	// others.
	target := strings.TrimSuffix(strings.TrimPrefix(pattern, tempPrefix), "-*")
	return &faultFile{outboxFile: file, owner: f, target: target}, nil
}

func (f *faultFS) rename(oldPath, newPath string) error {
	if f.shouldFail("rename", filepath.Base(newPath)) {
		return f.err
	}
	return f.osOutboxFS.rename(oldPath, newPath)
}

func (f *faultFS) remove(name string) error {
	if f.shouldFail("remove", filepath.Base(name)) {
		return f.err
	}
	return f.osOutboxFS.remove(name)
}

func (f *faultFS) syncDir(dir string) error {
	if f.shouldFail("syncDir", "") {
		return f.err
	}
	return f.osOutboxFS.syncDir(dir)
}

// faultFile is a file of the host with a broken operation.
type faultFile struct {
	outboxFile
	owner  *faultFS
	target string
}

func (f *faultFile) Write(payload []byte) (int, error) {
	if f.owner.shouldFail("write", f.target) {
		return 0, f.owner.err
	}
	return f.outboxFile.Write(payload)
}

func (f *faultFile) sync() error {
	if f.owner.shouldFail("sync", f.target) {
		return f.owner.err
	}
	return f.outboxFile.sync()
}

func (f *faultFile) close() error {
	if f.owner.shouldFail("close", f.target) {
		return f.owner.err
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
		if strings.HasPrefix(name, tempPrefix) || name == statusName || name == statusErrorName {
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
	for _, op := range []string{"write", "sync", "close", "rename", "syncDir"} {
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

// The commit of a reservation replaces the reservation with the event of the
// attempt. A failure of the write of the event leaves the reservation: the
// attempt was dispatched, so its outcome is unknown and the recovery
// reports it as an ambiguous attempt. A failure of the flush of the
// directory leaves the event on the disk, and the event wins over the
// reservation.
func TestTheCommitThatCouldNotBeWrittenLeavesTheAttemptOnRecord(t *testing.T) {
	cases := map[string]bool{
		// The event was not written: the reservation is the only record of the
		// attempt, so the recovery reports an ambiguous attempt.
		"write": true, "sync": true, "close": true, "rename": true,
		// The event is on the disk: the recovery keeps the event and drops the
		// reservation.
		"syncDir": false,
	}
	for op, wantAmbiguous := range cases {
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
			// The attempt reached the provider: the reservation is armed before
			// the commit, so a failure of the commit leaves the armed
			// reservation behind and the recovery reports the attempt.
			if err := outbox.arm(reservation); err != nil {
				t.Fatalf("arm: %v", err)
			}
			fs.armed = true
			if _, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}); err == nil {
				t.Fatal("the commit reported success, want the error of the file system")
			}
			if state := outbox.status(); state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed commit")
			}
			// The gateway restarts: the attempt is on record exactly once.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending != 1 {
				t.Fatalf("pending = %d, want 1: the attempt must be on record exactly once", state.Pending)
			}
			if state.Reservations != 0 {
				t.Fatalf("reservations = %d, want 0: the reservation must not become a second attempt", state.Reservations)
			}
			events := reopened.events()
			if len(events) != 1 {
				t.Fatalf("events = %d, want 1", len(events))
			}
			var event usageEvent
			if err := json.Unmarshal(events[0].Payload, &event); err != nil {
				t.Fatalf("read the event: %v", err)
			}
			ambiguous := event.Outcome == outcomeAmbiguous
			if ambiguous != wantAmbiguous {
				t.Fatalf("outcome = %q, ambiguous = %v, want ambiguous = %v", event.Outcome, ambiguous, wantAmbiguous)
			}
		})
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
