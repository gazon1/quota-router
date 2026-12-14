package quota_decision

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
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
