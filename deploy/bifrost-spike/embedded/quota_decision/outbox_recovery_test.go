package quota_decision

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// A dead letter that cannot be read is a loss, not a crash. The spool keeps
// the file under a name that says so, reports the loss and never puts a
// missing entry into its state: the state is read by the health check, and a
// missing entry would take the gateway down.
func TestUsageOutboxQuarantinesAnUnreadableDeadLetter(t *testing.T) {
	dir := t.TempDir()
	dead := deadFileName(eventFileName(usageEvent{RequestID: "req-1", Attempt: 1}))
	if err := os.WriteFile(filepath.Join(dir, dead), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write the dead letter: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	state := outbox.status()
	if state.DeadLetter != 0 {
		t.Fatalf("dead letters = %d, want 0: the file could not be read", state.DeadLetter)
	}
	if state.Corrupt != 1 {
		t.Fatalf("corrupt files = %d, want 1", state.Corrupt)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a lost dead letter")
	}
	if _, err := os.Stat(filepath.Join(dir, corruptPrefix+dead)); err != nil {
		t.Fatalf("the dead letter was not kept for the operator: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
}

// A quarantined file stays a loss after the restart: the spool does not
// become healthy again behind the back of the operator.
func TestUsageOutboxKeepsTheCorruptionAcrossTheRestart(t *testing.T) {
	dir := t.TempDir()
	name := eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})
	if err := os.WriteFile(filepath.Join(dir, name), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write the file: %v", err)
	}
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if first.status().Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a quarantine")
	}
	second, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := second.status()
	if state.Corrupt != 1 {
		t.Fatalf("corrupt files = %d, want 1 after the restart", state.Corrupt)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy after the restart, want an unhealthy spool")
	}
}

// The state file of a spool that cannot write its state is not the state of
// the spool. The marker of the failed write is what tells the health check
// that the file on the disk is the state of an earlier moment.
func TestUsageOutboxMarksAFailedStatusWrite(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	// The state of the spool is written and it carries the moment of the
	// write, so a health check can tell a fresh state from an old one.
	data, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var state outboxStatus
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("parse status: %v", err)
	}
	if state.UpdatedAtUnix == 0 || state.UpdatedAt == "" {
		t.Fatalf("the status does not carry the moment of the write: %+v", state)
	}

	// The state of the spool cannot be written any more.
	fs.renameErr = os.ErrPermission
	fs.renameErrFor = statusName
	if err := outbox.writeStatus(); err == nil {
		t.Fatal("the failed write of the state reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); err != nil {
		t.Fatalf("the marker of the failed write is not on the disk: %v", err)
	}
	assertPublishedStatusAbsent(t, dir)
	if outbox.status().Healthy {
		t.Fatal("the spool is healthy, want an unhealthy spool after a failed write of the state")
	}
}

// A directory flush can fail after both published files were renamed into
// place. At that point the files are current, but they are not durable, so
// they must not remain the state a health check reads.
func TestUsageOutboxWithdrawsThePublishedStateAfterAFailedDirectoryFlush(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("initial status: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, metricsName)); err != nil {
		t.Fatalf("the initial metric file is missing: %v", err)
	}

	// The status write and the metric write each flush the directory once;
	// the explicit flush after both is the third one and the one that fails.
	fs.op = "syncDir"
	fs.err = os.ErrPermission
	fs.skip = 2
	fs.armed = true
	if err := outbox.writeStatus(); err == nil {
		t.Fatal("the failed directory flush reported success")
	}
	assertPublishedStatusAbsent(t, dir)
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); err != nil {
		t.Fatalf("the failure marker is not on the disk: %v", err)
	}
	state := outbox.status()
	if state.Healthy || state.StorageErrors == 0 {
		t.Fatalf("state = %+v, want the failed flush to keep the spool unhealthy", state)
	}

	fs.armed = false
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("recovered status write: %v", err)
	}
	recovered, metrics := readPublishedStatus(t, dir)
	if recovered.Healthy || metricValue(t, metrics, "usage_outbox_healthy") != 0 {
		t.Fatal("the recovered files present the spool as healthy after a storage error")
	}
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); !os.IsNotExist(err) {
		t.Fatalf("the failure marker survived recovery: %v", err)
	}
}

// A later successful status write removes the failed marker only after the new
// status is durable. The error count stays sticky, so health does not silently
// reset in the same process.
func TestUsageOutboxRecoversTheStatusMarkerOnlyAfterASuccessfulWrite(t *testing.T) {
	dir := t.TempDir()
	fs := &testFS{}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("initial status: %v", err)
	}
	fs.renameErr = os.ErrPermission
	fs.renameErrFor = statusName
	if err := outbox.writeStatus(); err == nil {
		t.Fatal("failed status write reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); err != nil {
		t.Fatalf("failed status marker missing: %v", err)
	}
	fs.renameErr = nil
	fs.renameErrFor = ""
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("recovered status write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, statusErrorName)); !os.IsNotExist(err) {
		t.Fatalf("failed status marker survived a successful write: %v", err)
	}
	if outbox.status().Healthy {
		t.Fatal("storage errors became healthy without operator action")
	}
}

// A stale healthy status is replaced by the actual state before the gateway
// can be accepted as ready.
func TestAStaleHealthyStatusCannotMaskALostRecord(t *testing.T) {
	dir := t.TempDir()
	stale := outboxStatus{Healthy: true, UpdatedAt: time.Now().UTC().Format(time.RFC3339), UpdatedAtUnix: time.Now().Unix()}
	payload, _ := json.Marshal(stale)
	if err := os.WriteFile(filepath.Join(dir, statusName), payload, 0o600); err != nil {
		t.Fatalf("write stale status: %v", err)
	}
	name := eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})
	if err := os.WriteFile(filepath.Join(dir, name), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write corrupt event: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := outbox.writeStatus(); err != nil {
		t.Fatalf("write status: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var current outboxStatus
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatalf("parse status: %v", err)
	}
	if current.Healthy {
		t.Fatal("stale healthy status was not replaced by the actual unhealthy state")
	}
	if current.Corrupt != 1 {
		t.Fatalf("corrupt = %d, want 1", current.Corrupt)
	}
}

// The bound of the size counts the dead letters: a spool that refuses its
// events one by one must not grow past the bound it promised.
func TestUsageOutboxCountsTheDeadLettersInItsBound(t *testing.T) {
	dir := t.TempDir()
	event := usageEvent{RequestID: "req-1", Attempt: 1}
	size := int64(len(mustMarshal(t, event)))
	bound := 4*size + 512
	outbox, err := openUsageOutbox(dir, 100, bound)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	dead := 0
	for i := 0; i < 20; i++ {
		event.RequestID = fmt.Sprintf("req-%d", i)
		name, err := outbox.store(event)
		if err != nil {
			break
		}
		if err := outbox.deadLetter(name, "refused by the controller"); err != nil {
			break
		}
		dead++
	}
	if dead < 1 {
		t.Fatal("no dead letter was written at all")
	}
	if total := spoolSize(t, dir); total > bound {
		t.Fatalf("the spool holds %d bytes, the bound is %d", total, bound)
	}
}

// A file whose name and content disagree is not the event it claims to be:
// it is quarantined instead of delivered under an identity it does not own.
func TestUsageOutboxQuarantinesAnEventWithAForeignIdentity(t *testing.T) {
	dir := t.TempDir()
	name := eventFileName(usageEvent{RequestID: "req-1", Attempt: 1})
	foreign := usageEvent{RequestID: "req-2", Attempt: 1}
	if err := os.WriteFile(filepath.Join(dir, name), mustMarshal(t, foreign), 0o600); err != nil {
		t.Fatalf("write the file: %v", err)
	}
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want no event for a file with a foreign identity", pending)
	}
	if outbox.status().Corrupt != 1 {
		t.Fatal("the file with the foreign identity was not quarantined")
	}
}

// The dead letter is the final state of the event: a crash that left both
// files on the disk does not deliver the event again.
func TestUsageOutboxPrefersTheDeadLetterOfAnEvent(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	event := usageEvent{RequestID: "req-1", Attempt: 1}
	name, err := outbox.store(event)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.deadLetter(name, "refused by the controller"); err != nil {
		t.Fatalf("dead letter: %v", err)
	}
	// The crash between the write of the dead letter and the removal of the
	// event leaves both files on the disk.
	if err := os.WriteFile(filepath.Join(dir, name), mustMarshal(t, event), 0o600); err != nil {
		t.Fatalf("write the event back: %v", err)
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: the refusal of the controller must not be delivered again", state.Pending)
	}
	if state.DeadLetter != 1 {
		t.Fatalf("dead letters = %d, want 1", state.DeadLetter)
	}
}

// The delivery counter counts the events that were really delivered: a
// second removal of a file that is already gone is not a delivery.
func TestUsageOutboxCountsTheDeliveriesOnce(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := outbox.remove(name); err != nil {
		t.Fatalf("remove again: %v", err)
	}
	if delivered := outbox.status().Delivered; delivered != 1 {
		t.Fatalf("delivered = %d, want 1", delivered)
	}
}

// The reservation is the promise of the report: it is on the disk before the
// dispatch, and the commit of the attempt replaces it with the event.
func TestUsageOutboxReservesAndCommitsAnAttempt(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); err != nil {
		t.Fatalf("the reservation is not on the disk: %v", err)
	}
	if state := outbox.status(); state.Reservations != 1 {
		t.Fatalf("reservations = %d, want 1", state.Reservations)
	}
	name, err := outbox.commit(reservation, usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Outcome: outcomeSuccess})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatalf("the event is not on the disk: %v", err)
	}
	state := outbox.status()
	if state.Reservations != 0 || state.Pending != 1 {
		t.Fatalf("state = %+v, want one pending event and no reservation", state)
	}
}

// A reservation that survived the crash is an attempt whose outcome is
// unknown: it is reported as ambiguous, and the provider is never called
// again for it.
func TestUsageOutboxRecoversAReservationAsAnAmbiguousEvent(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := first.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1", Provider: "p", Model: "m"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The attempt reached the provider: the reservation is armed, and only
	// an armed reservation is reported after a crash.
	if err := first.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
	events := restarted.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want the event of the reservation", len(events))
	}
	var event usageEvent
	if err := json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatalf("parse the event: %v", err)
	}
	if event.RequestID != "req-1" || event.Attempt != 1 || event.DecisionID != "dec-1" {
		t.Fatalf("event = %+v, want the identity of the reservation", event)
	}
	if event.Outcome != outcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q", event.Outcome, outcomeAmbiguous)
	}
}

// A spool that is full refuses the reservation: the attempt is never
// dispatched, because an attempt nobody can record is a spend nobody knows.
func TestUsageOutboxRefusesAReservationPastItsBound(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := outbox.reserve(usageEvent{RequestID: "req-2", Attempt: 1}); err == nil {
		t.Fatal("the second reservation was accepted, want a refusal at the bound")
	}
}

// A reservation of an attempt that never reached the provider is released:
// there is no attempt to report, and the spool must not wait for a report
// that will never come.
func TestUsageOutboxReleasesAnUnusedReservation(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := outbox.release(reservation); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
	if state := outbox.status(); state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0", state.Reservations)
	}
}

// The bound of the spool holds under concurrency: the requests that arrive
// at the same time do not reserve the same place of the spool.
func TestUsageOutboxHoldsTheBoundUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 4, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	var granted atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < 32; i++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			if _, err := outbox.reserve(usageEvent{RequestID: fmt.Sprintf("req-%d", index), Attempt: 1}); err == nil {
				granted.Add(1)
			}
		}(i)
	}
	group.Wait()
	if granted.Load() > 4 {
		t.Fatalf("reservations = %d, want at most the bound of 4", granted.Load())
	}
	if state := outbox.status(); state.Reservations > 4 {
		t.Fatalf("reservations = %d, want at most the bound of 4", state.Reservations)
	}
}

// The gateway reserves the attempt before the dispatch and commits the
// reservation into the event of the attempt: the spool holds the attempt
// from the moment the request is bound to the decision.
func TestTheGatewayReservesTheAttemptBeforeTheDispatch(t *testing.T) {
	dir := t.TempDir()
	controller := decisionController(t, nil)
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: mustOutbox(t, dir),
	}
	ctx := decisionContext()
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook: %v", err)
	}
	// The reservation and the admission of the attempt happen right before
	// the dispatch, in the hook that runs before the provider is called.
	if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit != nil {
		t.Fatalf("PreLLMHook: %v (%v)", err, shortCircuit)
	}
	if state := plugin.outbox.status(); state.Reservations != 1 {
		t.Fatalf("reservations = %d, want the reservation of the attempt", state.Reservations)
	}
	// The attempt ends: the reservation becomes the event of the attempt.
	if _, _, err := plugin.PostLLMHook(ctx, chatUsageResponse(), nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	state := plugin.outbox.status()
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0 after the attempt", state.Reservations)
	}
	plugin.flushOutbox()
	state = plugin.outbox.status()
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0 after the flusher delivered the event", state.Pending)
	}
}

// A request the Controller refuses before the dispatch - an exhausted daily
// request budget - leaves no reservation behind: the attempt never happened,
// so the spool must not report it.
func TestARefusedAdmissionLeavesNoReservation(t *testing.T) {
	dir := t.TempDir()
	controller := decisionControllerWithAdmission(t, nil, http.StatusTooManyRequests)
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: mustOutbox(t, dir),
	}
	ctx := decisionContext()
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook: %v", err)
	}
	// The Controller refuses the attempt before the dispatch: the request is
	// refused in the hook that runs before the provider is called.
	if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit == nil {
		t.Fatalf("PreLLMHook: %v (%v), want a refusal", err, shortCircuit)
	}
	state := plugin.outbox.status()
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0: the attempt was refused before the dispatch", state.Reservations)
	}
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: the attempt was refused before the dispatch", state.Pending)
	}
	if state.Healthy != true {
		t.Fatalf("healthy = %v, want true: a refused request is not a storage failure", state.Healthy)
	}
}

// A spool that cannot hold the reservation refuses the request before the
// dispatch: the gateway does not spend a request it cannot account for.
func TestAFullSpoolRefusesTheRequestBeforeTheDispatch(t *testing.T) {
	dir := t.TempDir()
	controller := decisionController(t, nil)
	defer controller.Close()

	outbox, err := openUsageOutbox(dir, 1, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.reserve(usageEvent{RequestID: "req-0", Attempt: 1}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	ctx := decisionContext()
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook: %v", err)
	}
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	if shortCircuit == nil {
		t.Fatal("the request was not refused, want a refusal before the dispatch")
	}
}

// spoolSize is the total size of the records the spool keeps. The state file
// and its marker are not records of the spool: they are the evidence of the
// state, not events.
func spoolSize(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the directory: %v", err)
	}
	var total int64
	for _, entry := range entries {
		if entry.Name() == statusName || entry.Name() == statusErrorName {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatalf("stat %s: %v", entry.Name(), err)
		}
		total += info.Size()
	}
	return total
}

// decisionController is the double of the Controller: it answers the
// decision, the consumption and the usage.
func decisionController(t *testing.T, onUsage func(http.ResponseWriter)) *httptest.Server {
	return decisionControllerWithAdmission(t, onUsage, http.StatusOK)
}

// decisionControllerWithAdmission is the double of the Controller with the
// answer of the admission of an attempt: a status other than 200 refuses the
// attempt, the way an exhausted daily request budget refuses it.
func decisionControllerWithAdmission(t *testing.T, onUsage func(http.ResponseWriter), admission int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/consume"):
			_ = json.NewEncoder(w).Encode(consumeDoc{
				DecisionID: "dec-a", SessionID: "sess-a", Consumed: true,
				SelectedDeployment: "stub-account-a/anything",
			})
		case strings.HasSuffix(r.URL.Path, "/admit"):
			// The daily request budget of the account is charged before the
			// dispatch: the double admits every attempt.
			if admission != http.StatusOK {
				w.WriteHeader(admission)
				_, _ = w.Write([]byte(`{"admitted":false,"reason":"the daily request budget is exhausted"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true})
		case strings.HasPrefix(r.URL.Path, "/v1/usage"):
			if onUsage != nil {
				onUsage(w)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a",
			})
		}
	}))
}

// decisionContext is the context of a request that carries a decision.
func decisionContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a",
		defaultSessionHeader:  "sess-a",
	})
	return ctx
}
