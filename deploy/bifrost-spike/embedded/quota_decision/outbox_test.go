package quota_decision

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testFS is the file system of the host with the failures and the calls the
// tests need to see.
type testFS struct {
	osOutboxFS
	removeErr error
	// removeErrFor limits the failure of a removal to one name, so a test
	// can break the removal of a reservation without breaking the removals
	// of the events.
	removeErrFor string
	syncDirCalls int
	// syncDirErr fails the flush of the directory. syncDirErrAfter fails it
	// after the given number of successful flushes, so a test can break the
	// flush that follows one specific step.
	syncDirErr      error
	syncDirErrAfter int
	fileSyncs       int
	// renameErr fails the rename of a file. renameErrFor limits the failure
	// to one name, so a test can break the write of the state without
	// breaking the writes of the events.
	renameErr    error
	renameErrFor string
}

func (f *testFS) remove(name string) error {
	if f.removeErr != nil && (f.removeErrFor == "" || filepath.Base(name) == f.removeErrFor) {
		return f.removeErr
	}
	return f.osOutboxFS.remove(name)
}

func (f *testFS) syncDir(dir string) error {
	f.syncDirCalls++
	if f.syncDirErr != nil && f.syncDirCalls > f.syncDirErrAfter {
		return f.syncDirErr
	}
	return f.osOutboxFS.syncDir(dir)
}

func (f *testFS) rename(oldPath, newPath string) error {
	if f.renameErr != nil && (f.renameErrFor == "" || filepath.Base(newPath) == f.renameErrFor) {
		return f.renameErr
	}
	return f.osOutboxFS.rename(oldPath, newPath)
}

func (f *testFS) createTemp(dir, pattern string) (outboxFile, error) {
	file, err := f.osOutboxFS.createTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	return &countingFile{outboxFile: file, owner: f}, nil
}

// countingFile counts the flushes of the content of the file.
type countingFile struct {
	outboxFile
	owner *testFS
}

func (f *countingFile) sync() error {
	f.owner.fileSyncs++
	return f.outboxFile.sync()
}

// The spool holds an event until the Controller accepts it: the event is on
// disk, the spool knows it, and removing it is what an accepted delivery
// does.
func TestUsageOutboxStoresAndRemovesEvents(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
	events := outbox.events()
	if len(events) != 1 || events[0].Name != name {
		t.Fatalf("events = %+v, want the stored event", events)
	}
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want 0", pending)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("the event file is still on disk: %v", err)
	}
}

func TestUsageOutboxRefusesNonPositiveBounds(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		events int
		bytes  int64
	}{
		{name: "zero events", events: 0, bytes: 1 << 20},
		{name: "zero bytes", events: 10, bytes: 0},
		{name: "negative events", events: -1, bytes: 1 << 20},
		{name: "negative bytes", events: 10, bytes: -1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := openUsageOutbox(t.TempDir(), testCase.events, testCase.bytes); err == nil {
				t.Fatalf("openUsageOutbox accepted %s", testCase.name)
			}
		})
	}
}

// The identity of an event is the request id and the attempt. The attempts of
// one request are different events, and they must not land in the same file
// of the spool: a file that carries the second attempt would replace the
// first one and the accounting of the first attempt would be lost.
func TestUsageOutboxKeepsTheAttemptsOfARequestApart(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	first, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store the first attempt: %v", err)
	}
	second, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 2})
	if err != nil {
		t.Fatalf("store the second attempt: %v", err)
	}
	if first == second {
		t.Fatalf("both attempts are in the file %s: the attempt is not part of the identity", first)
	}
	if pending, _ := outbox.counts(); pending != 2 {
		t.Fatalf("pending = %d, want the two attempts", pending)
	}
	// The name of the file carries the attempt, so an operator can read the
	// identity of the event from the directory of the spool.
	if want := "-2-"; !contains(filepath.Base(second), want) {
		t.Fatalf("the name of the file %s does not carry the attempt", second)
	}
}

// An event without a real attempt number has no identity, so the spool
// refuses it: nothing is written under the name of the attempt zero, and a
// file that carries such an event is quarantined instead of being delivered.
func TestUsageOutboxRefusesAnEventWithoutAnAttempt(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	for _, attempt := range []int{0, -1} {
		if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: attempt}); err == nil {
			t.Fatalf("the event with the attempt %d was stored: it has no identity", attempt)
		}
		if _, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: attempt}); err == nil {
			t.Fatalf("the reservation with the attempt %d was written: it has no identity", attempt)
		}
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want 0: the events without an attempt were refused", pending)
	}
	if state := outbox.status(); state.Reservations != 0 || state.Corrupt != 0 {
		t.Fatalf("state = %+v, want no reservation and no quarantined file", state)
	}

	// A file of a previous run that carries an event without an attempt is
	// quarantined at the recovery: it is never delivered under a name it
	// does not own.
	name := fmt.Sprintf("%sreq-1-0-%s.json", eventPrefix, identityHash("req-1"))
	payload, err := json.Marshal(usageEvent{RequestID: "req-1", Attempt: 0})
	if err != nil {
		t.Fatalf("marshal the event: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o600); err != nil {
		t.Fatalf("write the event file: %v", err)
	}
	recovered, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open the outbox again: %v", err)
	}
	if pending, _ := recovered.counts(); pending != 0 {
		t.Fatalf("pending = %d, want 0: the event without an attempt was not delivered", pending)
	}
	state := recovered.status()
	if state.Corrupt != 1 {
		t.Fatalf("corrupt = %d, want 1: the event without an attempt was quarantined", state.Corrupt)
	}
	if state.Healthy {
		t.Fatalf("healthy = true, want false: a quarantined event needs an operator")
	}
}

// The same attempt written twice is one event: the second write replaces the
// first one instead of adding a copy.
func TestUsageOutboxReplacesTheEventOfTheSameAttempt(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	first, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	second, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
	if err != nil {
		t.Fatalf("store again: %v", err)
	}
	if first != second {
		t.Fatalf("the names differ: %s and %s", first, second)
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want one event", pending)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the directory: %v", err)
	}
	files := 0
	for _, entry := range entries {
		if isEventName(entry.Name()) {
			files++
		}
	}
	if files != 1 {
		t.Fatalf("the spool holds %d event files, want one", files)
	}
}

// The events of a run of the gateway are the pending events of the next one:
// the spool is on a volume, so a restart of the gateway does not lose them.
// The attempts of one request are two events, and both of them are taken
// over.
func TestUsageOutboxTakesOverTheEventsOfAPreviousRun(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := first.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := first.store(usageEvent{RequestID: "req-1", Attempt: 2}); err != nil {
		t.Fatalf("store: %v", err)
	}
	second, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if pending, _ := second.counts(); pending != 2 {
		t.Fatalf("pending = %d, want the two attempts of the previous run", pending)
	}
	events := second.events()
	if len(events) != 2 {
		t.Fatalf("events = %d, want the two attempts of the previous run", len(events))
	}
}

// A crash between the creation of the temporary file and the rename leaves a
// temporary file behind. It was never committed, so it is not an event: it
// must not be delivered and it must not count as a backlog.
func TestUsageOutboxIgnoresTheTemporaryFileOfACrash(t *testing.T) {
	dir := t.TempDir()
	leftover := filepath.Join(dir, tempPrefix+"crash")
	if err := os.WriteFile(leftover, []byte("{\"request_id\":\"req-1\""), 0o600); err != nil {
		t.Fatalf("write the leftover file: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want no event for a temporary file", pending)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("the temporary file is still on disk: %v", err)
	}
}

// A file of the spool that cannot be read is not deleted: it is renamed, so
// the operator sees what was lost instead of finding a gap.
func TestUsageOutboxQuarantinesAnUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	name := eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})
	if err := os.WriteFile(filepath.Join(dir, name), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write the file: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want no event for an unreadable file", pending)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("the unreadable file was not taken out of the way: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, corruptPrefix+name)); err != nil {
		t.Fatalf("the unreadable file was not kept for the operator: %v", err)
	}
	if state := outbox.status(); state.StorageErrors == 0 {
		t.Fatal("the unreadable file is not visible in the state of the spool")
	}
}

// The spool is bounded: an event that does not fit is refused and the
// refusal is an error, so a gateway that cannot reach the Controller does
// not fill the disk of its host and does not lose events silently.
func TestUsageOutboxRefusesAnEventPastItsBound(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the second event was accepted, want a refusal at the bound")
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the first event only", pending)
	}
}

// The bound on the size counts the difference: a rewrite of an event that is
// already in the spool replaces the old size, so the spool must not grow by
// the whole payload of the rewrite.
func TestUsageOutboxChecksTheBoundOnARewrite(t *testing.T) {
	dir := t.TempDir()
	small := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}
	big := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess, ErrorClass: classProviderError, Model: "a-very-long-model-name-for-the-bound"}
	size := int64(len(mustMarshal(t, small)))
	outbox, err := openUsageOutbox(dir, 10, size+8)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(small); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(big); err == nil {
		t.Fatal("the rewrite was accepted, want a refusal at the bound")
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the event of the first write", pending)
	}
	payload, err := os.ReadFile(filepath.Join(dir, eventFileName(small)))
	if err != nil {
		t.Fatalf("read the event: %v", err)
	}
	if string(payload) != string(mustMarshal(t, small)) {
		t.Fatal("the refused rewrite replaced the event that was in the spool")
	}
}

// A spool that is full refuses the record and says so with a stable code and
// a counter. The counter is never reset by a later success: a record that
// was refused is a usage event that was not recorded, and the operator has
// to see it.
func TestUsageOutboxRefusesWithACodeAndACounter(t *testing.T) {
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
	state := outbox.status()
	if state.Refused != 1 || state.RefusedReason != reasonMaxEvents {
		t.Fatalf("state = %+v, want one refusal with the code %q", state, reasonMaxEvents)
	}
	// A later success does not erase the trace of the refusal.
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	if state := outbox.status(); state.Refused != 1 || state.RefusedReason != reasonMaxEvents {
		t.Fatalf("state = %+v, want the refusal to survive a later success", state)
	}
}

// The bound on the size refuses the record with its own code: an operator
// has to know which bound of the spool was reached.
func TestUsageOutboxRefusesWithTheCodeOfTheByteBound(t *testing.T) {
	dir := t.TempDir()
	small := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}
	outbox, err := openUsageOutbox(dir, 10, int64(len(mustMarshal(t, small)))+8)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(small); err != nil {
		t.Fatalf("store: %v", err)
	}
	big := small
	big.Model = "a-very-long-model-name-for-the-bound"
	if _, err := outbox.store(big); err == nil {
		t.Fatal("the spool accepted an event past its byte bound")
	}
	if state := outbox.status(); state.Refused != 1 || state.RefusedReason != reasonMaxBytes {
		t.Fatalf("state = %+v, want one refusal with the code %q", state, reasonMaxBytes)
	}
}

// A spool that refused a record is not healthy. A usage event that was not
// recorded is a loss, and a gateway that reports a healthy usage path after
// it hides the loss from the operator.
func TestARefusalMakesTheSpoolUnhealthy(t *testing.T) {
	t.Run("the bound of the count", func(t *testing.T) {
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
		state := outbox.status()
		if state.Healthy {
			t.Fatal("the spool is healthy after a refusal: a usage event was lost")
		}
		if state.Reason != reasonMaxEvents {
			t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxEvents)
		}
	})

	t.Run("the bound of the size", func(t *testing.T) {
		dir := t.TempDir()
		small := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}
		outbox, err := openUsageOutbox(dir, 10, int64(len(mustMarshal(t, small)))+8)
		if err != nil {
			t.Fatalf("open outbox: %v", err)
		}
		if _, err := outbox.store(small); err != nil {
			t.Fatalf("store: %v", err)
		}
		big := small
		big.Model = "a-very-long-model-name-for-the-bound"
		if _, err := outbox.store(big); err == nil {
			t.Fatal("the spool accepted an event past its byte bound")
		}
		state := outbox.status()
		if state.Healthy {
			t.Fatal("the spool is healthy after a refusal: a usage event was lost")
		}
		if state.Reason != reasonMaxBytes {
			t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxBytes)
		}
	})
}

// A delivery that succeeds does not repair the history of the refusals: the
// event that was not recorded is lost, and the operator has to see it.
func TestASuccessfulDeliveryDoesNotMakeTheSpoolHealthyAgain(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 2, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := outbox.store(usageEvent{RequestID: fmt.Sprintf("req-%d", attempt), Attempt: 1}); err != nil {
			t.Fatalf("store: %v", err)
		}
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-3", Attempt: 1}); err == nil {
		t.Fatal("the full spool accepted another event")
	}
	// The Controller accepts the events: the spool waits for nothing and no
	// error of the file system happened.
	for _, event := range outbox.events() {
		if err := outbox.remove(event.Name); err != nil {
			t.Fatalf("remove: %v", err)
		}
	}
	outbox.noteDelivery()
	state := outbox.status()
	if state.Healthy {
		t.Fatal("the spool is healthy after a refusal: a usage event was lost")
	}
	if state.Refused != 1 {
		t.Fatalf("refused = %d, want the refusal to survive the delivery", state.Refused)
	}
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want no event that waits", state.Pending)
	}
	if state.Reason != reasonMaxEvents {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxEvents)
	}
}

// The history of the refusals survives the restart of the gateway: the count
// is the evidence of a lost usage event, and the evidence is on the disk.
func TestTheHistoryOfTheRefusalsSurvivesTheRestart(t *testing.T) {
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
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	// The file itself holds the count: the evidence is on the disk and not
	// only in the memory of the gateway.
	raw, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read the state of the spool: %v", err)
	}
	var saved struct {
		Refused       int    `json:"refused"`
		RefusedReason string `json:"refused_reason"`
		Healthy       bool   `json:"healthy"`
		Reason        string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("parse the state of the spool: %v", err)
	}
	if saved.Refused != 1 || saved.RefusedReason != reasonMaxEvents {
		t.Fatalf("the state of the spool holds %d refusals with the code %q, want one with %q",
			saved.Refused, saved.RefusedReason, reasonMaxEvents)
	}
	if saved.Healthy || saved.Reason != reasonMaxEvents {
		t.Fatalf("the state of the spool says healthy=%v reason=%q, want an unhealthy spool with %q",
			saved.Healthy, saved.Reason, reasonMaxEvents)
	}

	reopened, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Refused != 1 || state.RefusedReason != reasonMaxEvents {
		t.Fatalf("state = %+v, want the refusal of the previous run", state)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy after the restart: a usage event was lost before it")
	}
	if state.Reason != reasonMaxEvents {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxEvents)
	}
}

// The history of the refusals survives the restart even when the events
// that were in the spool were delivered before it: the delivery does not
// erase the loss that happened before it.
func TestTheHistoryOfTheRefusalsSurvivesTheRestartAfterADelivery(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the full spool accepted another event")
	}
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	outbox.noteDelivery()
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}

	reopened, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Refused != 1 {
		t.Fatalf("refused = %d, want the refusal to survive the restart", state.Refused)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy after the restart: a usage event was lost before it")
	}
}

// The code of the bound that refused the record survives the restart as
// well: an operator has to know which bound of the spool was reached.
func TestTheCodeOfTheRefusalSurvivesTheRestart(t *testing.T) {
	dir := t.TempDir()
	small := usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}
	outbox, err := openUsageOutbox(dir, 10, int64(len(mustMarshal(t, small)))+8)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(small); err != nil {
		t.Fatalf("store: %v", err)
	}
	big := small
	big.Model = "a-very-long-model-name-for-the-bound"
	if _, err := outbox.store(big); err == nil {
		t.Fatal("the spool accepted an event past its byte bound")
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	reopened, err := openUsageOutbox(dir, 10, int64(len(mustMarshal(t, small)))+8)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.RefusedReason != reasonMaxBytes {
		t.Fatalf("refused_reason = %q, want %q", state.RefusedReason, reasonMaxBytes)
	}
	if state.Reason != reasonMaxBytes {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonMaxBytes)
	}
}

// Several refusals grow the counter, and nothing lowers it: a delivery, a
// write and a recovery all leave the count of the lost events alone.
func TestTheCountOfTheRefusalsGrowsMonotonically(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	for attempt := 2; attempt <= 4; attempt++ {
		if _, err := outbox.store(usageEvent{RequestID: fmt.Sprintf("req-%d", attempt), Attempt: 1}); err == nil {
			t.Fatalf("the full spool accepted the event %d", attempt)
		}
	}
	if state := outbox.status(); state.Refused != 3 {
		t.Fatalf("refused = %d, want three refusals", state.Refused)
	}
	// A delivery and a recovery do not lower the count.
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	outbox.noteDelivery()
	outbox.endCycle("")
	if state := outbox.status(); state.Refused != 3 {
		t.Fatalf("refused = %d, want the count of three refusals to survive", state.Refused)
	}
	if state := outbox.status(); state.Healthy {
		t.Fatal("the spool is healthy: three usage events were lost")
	}
}

// The code of the state says which thing an operator has to look at first.
// A refusal comes first: a record that was never written is a loss, and the
// loss is worse than the events that wait for the delivery.
func TestTheCodeOfTheStateFollowsItsPriority(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	// The spool holds an event that waits and refused another one.
	if _, err := outbox.store(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the full spool accepted another event")
	}
	state := outbox.status()
	if state.Pending != 1 || state.Refused != 1 {
		t.Fatalf("state = %+v, want one event that waits and one refusal", state)
	}
	if state.Reason != reasonMaxEvents {
		t.Fatalf("reason = %q, want %q: the refusal comes before the backlog", state.Reason, reasonMaxEvents)
	}

	// A spool without a refusal reports the backlog.
	other, err := openUsageOutbox(t.TempDir(), 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := other.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if state := other.status(); state.Reason != reasonBacklog {
		t.Fatalf("reason = %q, want %q", state.Reason, reasonBacklog)
	}
}

// The write of an event is durable when it returns without an error: the
// content of the file is flushed, the file is renamed and the directory is
// flushed as well, so the rename itself survives a crash of the system.
func TestUsageOutboxFlushesTheFileAndTheDirectory(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if fs.fileSyncs == 0 {
		t.Fatal("the content of the event was not flushed")
	}
	if fs.syncDirCalls == 0 {
		t.Fatal("the directory of the spool was not flushed")
	}
}

// A removal that fails keeps the event in the spool: the file is still on the
// disk, so the spool must not forget it. A spool that counts a leftover file
// as delivered calls an empty spool one that is not empty.
func TestUsageOutboxKeepsTheEventWhenTheRemovalFails(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	fs.removeErr = os.ErrPermission
	if err := outbox.remove(name); err == nil {
		t.Fatal("the removal reported success, want the error of the file system")
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the event that is still on the disk", pending)
	}
	state := outbox.status()
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a failed removal")
	}
	if state.StorageErrors == 0 {
		t.Fatal("the failed removal is not visible in the state of the spool")
	}
	fs.removeErr = nil
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool", pending)
	}
}

// The refusal of the Controller is not a license to destroy the event: the
// event becomes a dead letter, the file stays on the disk with the reason of
// the refusal, and the spool reports that it is not healthy until an
// operator looks at it.
func TestUsageOutboxDeadLettersATerminalRefusal(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.deadLetter(name, "refused by the controller"); err != nil {
		t.Fatalf("dead letter: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want the event out of the pending state", pending)
	}
	state := outbox.status()
	if state.DeadLetter != 1 {
		t.Fatalf("dead letters = %d, want 1", state.DeadLetter)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a refusal")
	}
	if len(state.DeadReasons) != 1 || state.DeadReasons[0] != "refused by the controller" {
		t.Fatalf("reasons = %+v, want the reason of the refusal", state.DeadReasons)
	}
	// The file of the dead letter is on the disk: the event is not lost.
	dead := deadFileName(name)
	payload, err := os.ReadFile(filepath.Join(dir, dead))
	if err != nil {
		t.Fatalf("read the dead letter: %v", err)
	}
	var wrapper struct {
		Reason string          `json:"reason"`
		Event  json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &wrapper); err != nil {
		t.Fatalf("parse the dead letter: %v", err)
	}
	if wrapper.Reason != "refused by the controller" {
		t.Fatalf("reason = %q, want the reason of the refusal", wrapper.Reason)
	}
	var event usageEvent
	if err := json.Unmarshal(wrapper.Event, &event); err != nil {
		t.Fatalf("parse the event of the dead letter: %v", err)
	}
	if event.RequestID != "req-1" || event.Attempt != 1 {
		t.Fatalf("the event of the dead letter is %+v, want the refused event", event)
	}
	// A clean cycle does not make the refusal disappear.
	outbox.endCycle("")
	if outbox.status().Healthy {
		t.Fatal("the refusal is gone after a clean cycle")
	}
	// The refusal survives the restart of the gateway.
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state = restarted.status()
	if state.DeadLetter != 1 {
		t.Fatalf("dead letters = %d, want the dead letter of the previous run", state.DeadLetter)
	}
	if len(state.DeadReasons) != 1 || state.DeadReasons[0] != "refused by the controller" {
		t.Fatalf("reasons = %+v, want the reason of the refusal after the restart", state.DeadReasons)
	}
}

// The durable delivery of an event: the Controller is down when the attempt
// ends, the event stays in the spool, and the next run of the gateway
// delivers it when the Controller answers again.
func TestUsageEventSurvivesTheRestartOfTheGatewayAndTheController(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	var available atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	plugin := &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
		outbox: mustOutbox(t, dir),
	}
	_, _, _ = plugin.PostLLMHook(usageContext(), chatUsageResponse(), nil)
	if pending, _ := plugin.outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the undelivered event in the spool", pending)
	}

	// The gateway restarts: a new plugin takes the spool over and the
	// background retry delivers the event.
	restarted := &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
		outbox: mustOutbox(t, dir),
	}
	available.Store(true)
	restarted.flushOutbox()
	if pending, _ := restarted.outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool after the delivery", pending)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want one background delivery", calls.Load())
	}
}

// Both attempts of a request reach the Controller: the spool carries them
// one by one and the Controller holds one row per attempt.
func TestUsageOutboxDeliversEveryAttemptOfARequest(t *testing.T) {
	dir := t.TempDir()
	var rows atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event usageEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if event.RequestID == "req-1" && event.Attempt == 1 {
			rows.Add(1)
		}
		if event.RequestID == "req-1" && event.Attempt == 2 {
			rows.Add(10)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	outbox := mustOutbox(t, dir)
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 2}); err != nil {
		t.Fatalf("store: %v", err)
	}
	plugin := &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
		outbox: outbox,
	}
	plugin.flushOutbox()
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool after the deliveries", pending)
	}
	if rows.Load() != 11 {
		t.Fatalf("rows = %d, want one row for every attempt", rows.Load())
	}
}

// An event the Controller already holds is not lost and not retried for
// ever: the conflict leaves the spool, because the Controller has the event.
func TestUsageEventThatTheControllerAlreadyHoldsLeavesTheSpool(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	plugin := &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
		outbox: mustOutbox(t, dir),
	}
	_, _, _ = plugin.PostLLMHook(usageContext(), chatUsageResponse(), nil)
	plugin.flushOutbox()
	if pending, _ := plugin.outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool after the conflict", pending)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want one attempt for a conflict", calls.Load())
	}
	// A duplicate is a success for the accounting: the Controller holds the
	// event, so nothing was lost and the report must not say it was lost.
	_, _, _ = plugin.PostLLMHook(usageContext(), chatUsageResponse(), nil)
}

// The state of the spool is written where the health check of the container
// reads it: a backlog that grows is a gateway that is losing its events.
func TestUsageOutboxWritesItsStatus(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var state outboxStatus
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("parse status: %v", err)
	}
	if state.Pending != 1 {
		t.Fatalf("pending = %d, want the event in the spool", state.Pending)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool with a pending event")
	}
}

// The status files are two views of one sampled state. The metric file carries
// the counters of the JSON status, the last delivery in Prometheus time, and
// no payload or free-text error from the spool.
func TestUsageOutboxPublishesTheMetricContract(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	event := usageEvent{RequestID: "payload-request-secret", Attempt: 1, DecisionID: "payload-decision-secret"}
	if _, err := outbox.store(event); err != nil {
		t.Fatalf("store: %v", err)
	}
	outbox.noteDelivery()
	outbox.mu.Lock()
	outbox.lastError = "provider token secret-token"
	outbox.mu.Unlock()
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}

	state, metrics := readPublishedStatus(t, dir)
	if metrics != outbox.metricsText(state) {
		t.Fatal("status.prom is not the metric rendering of status.json")
	}
	lastDelivery, err := time.Parse(time.RFC3339, state.LastDelivery)
	if err != nil || state.LastDelivery == "" {
		t.Fatalf("last delivery = %q: %v", state.LastDelivery, err)
	}
	for name, want := range map[string]int64{
		"usage_outbox_pending":          int64(state.Pending),
		"usage_outbox_delivered":        int64(state.Delivered),
		"usage_outbox_dead_letter":      int64(state.DeadLetter),
		"usage_outbox_corrupt":          int64(state.Corrupt),
		"usage_outbox_reservations":     int64(state.Reservations),
		"usage_outbox_uncertain":        int64(state.Uncertain),
		"usage_outbox_bytes":            int64(state.Bytes),
		"usage_outbox_storage_errors":   int64(state.StorageErrors),
		"usage_outbox_recovery_errors":  int64(state.RecoveryErrors),
		"usage_outbox_healthy":          boolMetric(state.Healthy),
		"usage_outbox_last_delivery_at": lastDelivery.Unix(),
		"usage_outbox_updated_at_unix":  state.UpdatedAtUnix,
	} {
		if got := metricValue(t, metrics, name); got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
	}
	if !strings.Contains(metrics, `usage_outbox_last_error{reason="spool_error"} 1`) {
		t.Fatal("status.prom does not carry the stable error reason")
	}
	for _, secret := range []string{"payload-request-secret", "payload-decision-secret", "secret-token", dir} {
		if strings.Contains(metrics, secret) {
			t.Fatalf("status.prom carries private data %q", secret)
		}
	}

	// A failed metric write withdraws both published views and leaves the
	// failure marker. A later successful write publishes a fresh pair again.
	fs.renameErr = os.ErrPermission
	fs.renameErrFor = metricsName
	if err := outbox.writeStatus(); err == nil {
		t.Fatal("the failed metric write reported success")
	}
	assertPublishedStatusAbsent(t, dir)
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); err != nil {
		t.Fatalf("the failure marker is not on the disk: %v", err)
	}
	if outbox.status().Healthy {
		t.Fatal("the spool is healthy after a failed metric write")
	}

	fs.renameErr = nil
	fs.renameErrFor = ""
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("recovered status write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); !os.IsNotExist(err) {
		t.Fatalf("the failure marker survived recovery: %v", err)
	}
	state, metrics = readPublishedStatus(t, dir)
	if metrics != outbox.metricsText(state) || metricValue(t, metrics, "usage_outbox_healthy") != 0 {
		t.Fatal("the recovered files do not carry the actual unhealthy state")
	}
}

func readPublishedStatus(t *testing.T, dir string) (outboxStatus, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var state outboxStatus
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("parse status: %v", err)
	}
	metrics, err := os.ReadFile(filepath.Join(dir, metricsName))
	if err != nil {
		t.Fatalf("read metrics: %v", err)
	}
	return state, string(metrics)
}

func assertPublishedStatusAbsent(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{statusName, metricsName} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("the published %s survived a failed status write: %v", name, err)
		}
	}
}

func metricValue(t *testing.T, text string, name string) int64 {
	t.Helper()
	prefix := name + " "
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, prefix)), 10, 64)
		if err != nil {
			t.Fatalf("parse %s from %q: %v", name, line, err)
		}
		return value
	}
	t.Fatalf("status.prom has no %s metric", name)
	return 0
}

func boolMetric(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// contains reports whether the text carries the part.
func contains(text string, part string) bool {
	return len(text) >= len(part) && (len(part) == 0 || indexOf(text, part) >= 0)
}

// indexOf returns the place of the part in the text, or -1.
func indexOf(text string, part string) int {
	for i := 0; i+len(part) <= len(text); i++ {
		if text[i:i+len(part)] == part {
			return i
		}
	}
	return -1
}

// mustMarshal marshals the event for a comparison.
func mustMarshal(t *testing.T, event usageEvent) []byte {
	t.Helper()
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return payload
}

func mustOutbox(t *testing.T, dir string) *usageOutbox {
	t.Helper()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	return outbox
}
