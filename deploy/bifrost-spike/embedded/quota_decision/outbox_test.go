package quota_decision

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// The spool holds an event until the Controller accepts it: the event is on
// disk, the spool knows it, and removing it is what an accepted delivery
// does.
func TestUsageOutboxStoresAndRemovesEvents(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	name, err := outbox.store(map[string]any{"request_id": "req-1", "attempt": 1})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if pending, _ := outbox.status(); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
	events := outbox.events()
	if len(events) != 1 || events[0].Name != name {
		t.Fatalf("events = %+v, want the stored event", events)
	}
	outbox.remove(name)
	if pending, _ := outbox.status(); pending != 0 {
		t.Fatalf("pending = %d, want 0", pending)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("the event file is still on disk: %v", err)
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
	if _, err := outbox.store(map[string]any{"request_id": "req-1", "attempt": 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := outbox.store(map[string]any{"request_id": "req-2", "attempt": 1}); err == nil {
		t.Fatal("the second event was accepted, want a refusal at the bound")
	}
	if pending, _ := outbox.status(); pending != 1 {
		t.Fatalf("pending = %d, want the first event only", pending)
	}
}

// The events of a run of the gateway are the pending events of the next one:
// the spool is on a volume, so a restart of the gateway does not lose them.
func TestUsageOutboxTakesOverTheEventsOfAPreviousRun(t *testing.T) {
	dir := t.TempDir()
	first, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := first.store(map[string]any{"request_id": "req-1", "attempt": 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	second, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if pending, _ := second.status(); pending != 1 {
		t.Fatalf("pending = %d, want the event of the previous run", pending)
	}
}

// The durable delivery of an event: the Controller is down when the attempt
// ends, the event stays in the spool, and the next run of the gateway
// delivers it when the Controller answers again.
func TestUsageEventSurvivesTheRestartOfTheGatewayAndTheController(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The Controller is down for the three attempts of the request path.
		if calls.Add(1) <= 3 {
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
	if pending, _ := plugin.outbox.status(); pending != 1 {
		t.Fatalf("pending = %d, want the undelivered event in the spool", pending)
	}

	// The gateway restarts: a new plugin takes the spool over and the
	// background retry delivers the event.
	restarted := &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
		outbox: mustOutbox(t, dir),
	}
	restarted.flushOutbox()
	if pending, _ := restarted.outbox.status(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool after the delivery", pending)
	}
	if calls.Load() < 2 {
		t.Fatalf("usage requests = %d, want the retry of the event", calls.Load())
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
	if pending, _ := plugin.outbox.status(); pending != 0 {
		t.Fatalf("pending = %d, want an empty spool after the conflict", pending)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want one attempt for a conflict", calls.Load())
	}
}

// The state of the spool is written where the health check of the container
// reads it: a backlog that grows is a gateway that is losing its events.
func TestUsageOutboxWritesItsStatus(t *testing.T) {
	dir := t.TempDir()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if _, err := outbox.store(map[string]any{"request_id": "req-1", "attempt": 1}); err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := outbox.writeStatus(""); err != nil {
		t.Fatalf("write status: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, statusName))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("the status file is empty")
	}
}

func mustOutbox(t *testing.T, dir string) *usageOutbox {
	t.Helper()
	outbox, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	return outbox
}
