package quota_decision

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// usageEventContractFile finds the wire form of the usage event of the
// gateway in the repository. The file is the contract between the gateway
// and the Controller: both sides are proved against it.
func usageEventContractFile(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Skipf("cannot resolve the working directory: %v", err)
	}
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "usage-event.contract.json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skip("the contract of the usage event is not next to the embedded module")
	return ""
}

// usageEventContract reads the wire form of the usage event of the gateway.
func usageEventContract(t *testing.T) []usageEvent {
	t.Helper()
	raw, err := os.ReadFile(usageEventContractFile(t))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var document struct {
		Events []usageEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	if len(document.Events) != 2 {
		t.Fatalf("the contract names %d events, want two attempts of one request", len(document.Events))
	}
	return document.Events
}

// The event the gateway writes is the event the Controller reads: the two
// sides of the boundary share one document, so a change of the form on one
// side fails the test of the other side.
func TestTheEventOfTheGatewayIsTheEventOfTheContract(t *testing.T) {
	contract := usageEventContract(t)
	raw, err := os.ReadFile(usageEventContractFile(t))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var document struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	for i, event := range contract {
		written, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal the event: %v", err)
		}
		var form map[string]any
		if err := json.Unmarshal(written, &form); err != nil {
			t.Fatalf("parse the written event: %v", err)
		}
		if len(form) != len(document.Events[i]) {
			t.Fatalf("the written event has %d fields, the contract has %d: %v", len(form), len(document.Events[i]), form)
		}
		for name, want := range document.Events[i] {
			got, ok := form[name]
			if !ok {
				t.Fatalf("the written event has no field %q: %v", name, form)
			}
			if got != want {
				t.Fatalf("the field %q is %v, the contract says %v", name, got, want)
			}
		}
	}
}

// The two attempts of one request are two records of the spool, and the
// Controller receives both of them with their own identity. One attempt
// never replaces the other.
func TestTwoAttemptsOfOneRequestKeepTheirOwnIdentity(t *testing.T) {
	contract := usageEventContract(t)
	var mu sync.Mutex
	delivered := []map[string]any{}
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		delivered = append(delivered, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer controller.Close()

	outbox := mustOutbox(t, t.TempDir())
	for _, event := range contract {
		if _, err := outbox.store(event); err != nil {
			t.Fatalf("store the attempt: %v", err)
		}
	}
	if pending, _ := outbox.counts(); pending != 2 {
		t.Fatalf("pending = %d, want 2: the two attempts of one request are two records", pending)
	}
	names := map[string]bool{}
	for _, event := range outbox.events() {
		if names[event.Name] {
			t.Fatalf("the name %q is used twice", event.Name)
		}
		names[event.Name] = true
	}

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "commandcode-",
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	plugin.flushOutbox()

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 2 {
		t.Fatalf("delivered = %d, want 2", len(delivered))
	}
	seen := map[int]bool{}
	for _, payload := range delivered {
		attempt, ok := payload["attempt"].(float64)
		if !ok {
			t.Fatalf("the delivered event has no attempt: %v", payload)
		}
		if seen[int(attempt)] {
			t.Fatalf("the attempt %d was delivered twice", int(attempt))
		}
		seen[int(attempt)] = true
	}
	for _, event := range contract {
		found := false
		for _, payload := range delivered {
			if payload["attempt_id"] == event.AttemptID && payload["request_id"] == event.RequestID {
				found = true
			}
		}
		if !found {
			t.Fatalf("the attempt %q was not delivered: %v", event.AttemptID, delivered)
		}
	}
}

// A delivery that the Controller refused stays in the spool, and the retry
// after the restart of the gateway carries the identity of the attempt: a
// second attempt of the same request never replaces the first one.
func TestTheRedeliveryAfterTheRestartCarriesTheSameIdentity(t *testing.T) {
	contract := usageEventContract(t)
	var mu sync.Mutex
	delivered := []map[string]any{}
	failing := true
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		available := !failing
		if available {
			delivered = append(delivered, payload)
		}
		mu.Unlock()
		if !available {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer controller.Close()

	dir := t.TempDir()
	outbox := mustOutbox(t, dir)
	if _, err := outbox.store(contract[0]); err != nil {
		t.Fatalf("store the attempt: %v", err)
	}
	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "commandcode-",
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	plugin.flushOutbox()
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want 1: the refused event stays in the spool", pending)
	}

	// The gateway restarts: the event is still on the disk and still
	// belongs to the same attempt.
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen the spool: %v", err)
	}
	plugin.outbox = reopened
	mu.Lock()
	failing = false
	mu.Unlock()
	plugin.flushOutbox()

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 {
		t.Fatalf("delivered = %d, want 1", len(delivered))
	}
	if delivered[0]["attempt_id"] != contract[0].AttemptID {
		t.Fatalf("the redelivery carries %v, want %q", delivered[0]["attempt_id"], contract[0].AttemptID)
	}
	if delivered[0]["request_id"] != contract[0].RequestID {
		t.Fatalf("the redelivery carries %v, want %q", delivered[0]["request_id"], contract[0].RequestID)
	}
	if pending, _ := reopened.counts(); pending != 0 {
		t.Fatalf("pending = %d, want 0 after the delivery", pending)
	}
}

// An event whose identity does not belong to the reservation it replaces is
// not delivered: the Controller would attribute the observation to another
// attempt.
func TestAnEventWithAForeignIdentityIsNotCommitted(t *testing.T) {
	dir := t.TempDir()
	outbox := mustOutbox(t, dir)
	reservation, err := outbox.reserve(usageEvent{
		RequestID: "req-identity-1", Attempt: 1, AttemptID: "attempt-identity-1",
		DecisionID: "dec-identity-1", Provider: "commandcode-account-a", Model: "gpt-4o",
	})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// The event carries the identity of another attempt.
	if _, err := outbox.commit(reservation, usageEvent{
		RequestID: "req-identity-1", Attempt: 1, AttemptID: "attempt-identity-other",
		DecisionID: "dec-identity-1", Provider: "commandcode-account-a", Model: "gpt-4o",
		Outcome: outcomeSuccess, StreamState: "not_streamed",
	}); err == nil {
		t.Fatal("the spool committed an event with a foreign identity")
	}
	if pending, _ := outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want 0: the foreign event is not deliverable", pending)
	}
	// The reservation of the attempt is still there: the refusal lost
	// nothing.
	state := outbox.status()
	if state.Reservations != 1 {
		t.Fatalf("reservations = %d, want 1", state.Reservations)
	}
}

// The answer of the Controller belongs to the attempt it was asked about: a
// conflict for one attempt is the success of that attempt and says nothing
// about the other attempts of the spool.
func TestTheConflictOfOneAttemptDoesNotDeliverAnotherOne(t *testing.T) {
	contract := usageEventContract(t)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		attempt, _ := payload["attempt"].(float64)
		if int(attempt) == 1 {
			// The Controller holds the identity of the first attempt already.
			w.WriteHeader(http.StatusConflict)
			return
		}
		// The second attempt cannot be delivered yet.
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer controller.Close()

	outbox := mustOutbox(t, t.TempDir())
	for _, event := range contract {
		if _, err := outbox.store(event); err != nil {
			t.Fatalf("store the attempt: %v", err)
		}
	}
	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "commandcode-",
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	plugin.flushOutbox()

	pending, _ := outbox.counts()
	if pending != 1 {
		t.Fatalf("pending = %d, want 1: the conflict of one attempt delivered another one", pending)
	}
	events := outbox.events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	var report usageEvent
	if err := json.Unmarshal(events[0].Payload, &report); err != nil {
		t.Fatalf("parse the pending event: %v", err)
	}
	if report.Attempt != 2 || report.AttemptID != contract[1].AttemptID {
		t.Fatalf("the pending event is %+v, want the second attempt", report)
	}
}
