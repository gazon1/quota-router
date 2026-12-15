package quota_decision

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// The contract of the transitions of the spool, in one place: every
// invariant of the states of a record is proved here, and a violation of one
// of them fails the test that proves it.

// The reservation of an attempt is written before the dispatch. A reservation
// that cannot be written stops the request: a request that nobody accounts
// for is worse than a request that was refused.
func TestTheContractOfAReservationThatCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	fs := &faultFS{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, sticky: true}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	controller := decisionController(t, nil)
	defer controller.Close()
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
	fs.armed = true
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook: %v", err)
	}
	// The request is refused before the dispatch: the provider is not called.
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	if shortCircuit == nil {
		t.Fatal("the request was dispatched although its attempt could not be reserved")
	}
	if state := outbox.status(); state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0: the attempt was never reserved", state.Reservations)
	}
}

// A request that is refused before the dispatch leaves nothing behind. The
// reservation of an attempt is written in the hook that runs right before
// the provider is called, so a request that the gateway refuses earlier - a
// missing virtual key, a malformed request - never reserves an attempt and
// never becomes a usage event after the restart of the gateway.
func TestTheContractOfARequestRefusedBeforeTheDispatch(t *testing.T) {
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
	// The request never reaches the hook that runs before the dispatch: the
	// gateway refused it, so no attempt was reserved.
	if state := plugin.outbox.status(); state.Reservations != 0 || state.Pending != 0 {
		t.Fatalf("state = %+v, want no reservation and no event for a request that never reached a provider", state)
	}
	// The gateway restarts: nothing was promised, so nothing is reported.
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if state := reopened.status(); state.Pending != 0 || state.Reservations != 0 {
		t.Fatalf("state = %+v, want no event and no reservation after the restart", state)
	}
}

// A reservation that was never armed belongs to an attempt that never
// reached a provider: the recovery drops it instead of reporting it as an
// attempt with an unknown outcome. An attempt that never happened is never
// billed to the Controller.
func TestTheContractOfAReservationThatWasNeverArmed(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := first.reserve(usageEvent{RequestID: "req-1", Attempt: 1, DecisionID: "dec-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The reservation was never armed: the attempt never reached a provider.
	restarted, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := restarted.status()
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: an attempt that never reached a provider is not an event", state.Pending)
	}
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0: the reservation of an attempt that never happened is dropped", state.Reservations)
	}
	if events := restarted.events(); len(events) != 0 {
		t.Fatalf("events = %d, want 0", len(events))
	}
	if _, err := os.Stat(filepath.Join(dir, reservation)); !os.IsNotExist(err) {
		t.Fatalf("the reservation is still on the disk: %v", err)
	}
}

// The arming of a reservation is the durable proof that the attempt may
// have reached a provider. An arming that fails stops the request before
// the dispatch, and the reservation stays unarmed, so the recovery drops it
// instead of reporting an attempt that never happened.
func TestTheContractOfAnArmingThatFails(t *testing.T) {
	dir := t.TempDir()
	// The fault breaks the second write of the reservation: the first one is
	// the reservation itself, the second one is the arming.
	fs := &faultFS{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, sticky: true, skip: 1}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	controller := decisionController(t, nil)
	defer controller.Close()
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
	fs.armed = true
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook: %v", err)
	}
	// The attempt cannot be armed: the request is refused before the
	// dispatch, so the provider is not called.
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	if shortCircuit == nil {
		t.Fatal("the request was dispatched although its attempt could not be armed")
	}
	// The gateway restarts: the attempt never reached a provider, so no
	// event is reported to the Controller.
	reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: the attempt never reached a provider", state.Pending)
	}
	if events := reopened.events(); len(events) != 0 {
		t.Fatalf("events = %d, want 0: the attempt never reached a provider", len(events))
	}
}

// The event of an attempt stays visible for the background delivery until
// the Controller confirms the receipt of the event or says that it already
// holds it. A delivery that failed for a moment keeps the event in the
// spool.
func TestTheContractOfAnEventThatWaitsForItsDelivery(t *testing.T) {
	dir := t.TempDir()
	controller := decisionController(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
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
	// The attempt is admitted right before the dispatch: the reservation and
	// the admission happen in the hook that runs before the provider is
	// called.
	if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit != nil {
		t.Fatalf("PreLLMHook: %v (%v)", err, shortCircuit)
	}
	if _, _, err := plugin.PostLLMHook(ctx, chatUsageResponse(), nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	// The Controller is down: the event waits for the next cycle.
	if state := plugin.outbox.status(); state.Pending != 1 {
		t.Fatalf("pending = %d, want 1: the event waits for the delivery", state.Pending)
	}
	if events := plugin.outbox.events(); len(events) != 1 {
		t.Fatalf("events = %d, want 1: the flusher must see the event", len(events))
	}
}

// A dead letter stays on the disk and stays in the state of the spool across
// the restart of the gateway: a refusal of the Controller is not a license to
// destroy the only copy of the event, and a dead letter nobody sees is a
// dead letter nobody fixes.
func TestTheContractOfADeadLetterAcrossTheRestart(t *testing.T) {
	dir := t.TempDir()
	outbox := mustOutbox(t, dir)
	name, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.deadLetter(name, "the controller refused the event"); err != nil {
		t.Fatalf("dead letter: %v", err)
	}
	if state := outbox.status(); state.DeadLetter != 1 {
		t.Fatalf("dead letters = %d, want 1", state.DeadLetter)
	}
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	state := reopened.status()
	if state.DeadLetter != 1 {
		t.Fatalf("dead letters = %d, want 1 after the restart", state.DeadLetter)
	}
	if state.Healthy {
		t.Fatal("the spool is healthy with a dead letter: the refusal needs an operator")
	}
	if _, err := os.Stat(filepath.Join(dir, deadFileName(name))); err != nil {
		t.Fatalf("the dead letter is not on the disk: %v", err)
	}
}

// The bound of the spool counts every record it keeps, and a record that
// changes its state does not need a free slot: the transition of a
// reservation into an event is a replacement, not an addition.
func TestTheContractOfTheBoundOverTheStatesOfTheRecords(t *testing.T) {
	dir := t.TempDir()
	// Two records fit: an event and a reservation.
	outbox, err := openUsageOutbox(dir, 2, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-1", Attempt: 1, Outcome: outcomeSuccess}); err != nil {
		t.Fatalf("store: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-2", Attempt: 1})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := outbox.store(usageEvent{RequestID: "req-3", Attempt: 1, Outcome: outcomeSuccess}); err == nil {
		t.Fatal("the spool accepted a third record, want the bound of two")
	}
	// The reservation becomes the event of its attempt: the replacement
	// needs no free slot.
	if _, err := outbox.commit(reservation, usageEvent{RequestID: "req-2", Attempt: 1, Outcome: outcomeSuccess}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	state := outbox.status()
	if state.Pending != 2 {
		t.Fatalf("pending = %d, want 2", state.Pending)
	}
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0", state.Reservations)
	}
	// The bound still holds: a third record does not fit any more.
	if _, err := outbox.store(usageEvent{RequestID: "req-4", Attempt: 1, Outcome: outcomeSuccess}); err == nil {
		t.Fatal("the spool accepted a third record, want the bound of two")
	}
}
