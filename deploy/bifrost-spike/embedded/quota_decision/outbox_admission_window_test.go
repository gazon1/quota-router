package quota_decision

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// The window between the admission of an attempt and the arming of its
// reservation is the one place where the budget and the telemetry part
// company: the Controller has charged the attempt, and the attempt never
// reached a provider.
//
// The policy of the budget is deliberate and is not changed here: the
// admission is the unit the daily request budget is counted in, and it is
// not compensated when the dispatch that follows it does not happen. The
// telemetry is a different stream: it reports what a provider did, and an
// attempt that never reached a provider has nothing to report.
//
// The test proves that the window loses nothing that matters: the attempt is
// charged once, no provider is called, no usage event is invented, the
// restart of the gateway does not repeat the admission and the state of the
// spool never presents the missing telemetry as a delivered event.
func TestTheCrashBetweenTheAdmissionAndTheArmingChargesOnceAndReportsNothing(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	var admissions atomic.Int32
	var mu sync.Mutex
	consumed := false
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			mu.Lock()
			already := consumed
			consumed = true
			mu.Unlock()
			if already {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"decision already consumed"}`))
				return
			}
			answerConsumption(w, r, "openai/gpt-4o")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			admissions.Add(1)
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
		case strings.HasPrefix(r.URL.Path, "/v1/usage"):
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
		}
	}))
	defer controller.Close()

	dir := t.TempDir()
	// The arming of the reservation fails and so does the release of it: the
	// gateway cannot record anything about the attempt, and the disk keeps
	// the reservation of an attempt that was admitted and never dispatched.
	fs := &faultFS{rules: []*faultRule{
		{op: "write", targetPrefix: armIntentPrefix, err: os.ErrPermission, sticky: true},
		{op: "write", targetPrefix: releasedPrefix, err: os.ErrPermission, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open the spool: %v", err)
	}
	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	instance, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}

	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	fs.armed = true
	_, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest())
	if bifrostErr == nil {
		t.Fatal("the gateway dispatched a request whose arming failed")
	}
	if message := bifrostErr.Error.Message; !strings.Contains(message, "admission policy may count") {
		t.Fatalf("the refusal does not name the policy of the budget: %q", message)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0: the attempt never reached a provider", upstreamCalls.Load())
	}
	if admissions.Load() != 1 {
		t.Fatalf("admissions = %d, want 1: the attempt was charged once", admissions.Load())
	}
	// The reservation of the attempt is on the disk: the crash happened
	// between the admission and the dispatch.
	if reservations := countRecords(t, dir, resvPrefix); reservations != 1 {
		t.Fatalf("reservations on the disk = %d, want 1", reservations)
	}

	// The gateway stops. The attempt is on the disk and the gateway that
	// admitted it is gone.
	instance.Shutdown()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("the gateway did not stop: %v", err)
	}

	// The gateway restarts: a new plugin opens the same spool and a new
	// gateway serves the requests. The reservation was never armed, so the
	// attempt never reached a provider and there is nothing to report.
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen the spool: %v", err)
	}
	restarted := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: reopened,
	}
	state := restarted.outbox.status()
	if state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: an attempt that never reached a provider is not an event", state.Pending)
	}
	if state.Reservations != 0 {
		t.Fatalf("reservations = %d, want 0 after the restart", state.Reservations)
	}
	if state.Delivered != 0 {
		t.Fatalf("delivered = %d, want 0: the spool must not present the missing telemetry as a delivery", state.Delivered)
	}
	if events := restarted.outbox.events(); len(events) != 0 {
		t.Fatalf("events = %d, want 0 after the restart", len(events))
	}
	restartedInstance, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{restarted},
	})
	if err != nil {
		t.Fatalf("the gateway did not start again: %v", err)
	}
	defer restartedInstance.Shutdown()

	// The same request comes again to the restarted gateway: the decision is
	// consumed, so the gateway refuses it before the admission and before the
	// dispatch. The attempt of the window is not charged twice and no
	// provider is called.
	ctx2 := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := restartedInstance.ChatCompletionRequest(ctx2, chatRequest()); bifrostErr == nil {
		t.Fatal("the gateway accepted a request whose decision was consumed already")
	}
	if admissions.Load() != 1 {
		t.Fatalf("admissions = %d, want 1: the attempt must not be admitted twice", admissions.Load())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0: the attempt must not reach a provider twice", upstreamCalls.Load())
	}
}

// countRecords counts the records of the spool whose name has the prefix.
func countRecords(t *testing.T, dir string, prefix string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the spool: %v", err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			count++
		}
	}
	return count
}
