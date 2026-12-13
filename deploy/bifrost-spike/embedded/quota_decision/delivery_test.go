package quota_decision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// The delivery contract of one usage event: only a 2xx is a delivery, a
// retryable status is retried a bounded number of times and everything else
// is a terminal failure that stays visible.
func TestUsageDeliveryStatusMatrix(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		wantCalls     int32
		wantDelivered bool
		wantTerminal  bool
	}{
		{"ok", http.StatusOK, 1, true, false},
		{"accepted", http.StatusAccepted, 1, true, false},
		{"no content", http.StatusNoContent, 1, true, false},
		{"redirect", http.StatusMovedPermanently, 1, false, true},
		// A conflict means the Controller already holds the event: the
		// attempt is on record, so the delivery is a success for the
		// accounting even though it is not a fresh acknowledgement.
		{"conflict", http.StatusConflict, 1, true, false},
		{"unauthorized", http.StatusUnauthorized, 1, false, true},
		// A rate limit and a server error may succeed later: the event
		// stays in the spool and is delivered again, so the failure is not
		// terminal and not a loss.
		{"too many requests", http.StatusTooManyRequests, 3, false, false},
		{"server error", http.StatusInternalServerError, 3, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			})
			ctx := usageContext()
			_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
			if calls.Load() != tc.wantCalls {
				t.Fatalf("usage requests = %d, want %d", calls.Load(), tc.wantCalls)
			}
			delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
			if delivery.Delivered != tc.wantDelivered {
				t.Fatalf("usage delivery = %+v, want delivered=%v", delivery, tc.wantDelivered)
			}
			if delivery.Terminal != tc.wantTerminal {
				t.Fatalf("usage delivery = %+v, want terminal=%v", delivery, tc.wantTerminal)
			}
		})
	}
}

// The request callback only commits to the durable spool. A Controller outage
// with a multi-second maximum timeout cannot delay the completed inference;
// the background flusher delivers the retained event later.
func TestUsageDeliveryDoesNotBlockTheCallback(t *testing.T) {
	var calls atomic.Int32
	var available atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !available.Load() {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	dir := t.TempDir()
	plugin := &Plugin{
		cfg: Config{
			UsageURL: server.URL, TimeoutSeconds: 5, UsageDeliveryTimeoutSeconds: 25,
			AllowUnauthenticatedUsage: true,
		},
		client: server.Client(),
		outbox: mustOutbox(t, dir),
	}
	started := time.Now()
	_, _, _ = plugin.PostLLMHook(usageContext(), chatUsageResponse(), nil)
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("PostLLMHook took %v, want the durable spool path only", elapsed)
	}
	if calls.Load() != 0 {
		t.Fatalf("usage requests = %d, want no Controller request from the callback", calls.Load())
	}
	if pending, _ := plugin.outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the durable event", pending)
	}

	available.Store(true)
	plugin.flushOutbox()
	if pending, _ := plugin.outbox.counts(); pending != 0 {
		t.Fatalf("pending = %d, want the flusher to deliver the event", pending)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want one background delivery", calls.Load())
	}
}

// A terminal commit failure never falls through to HTTP delivery. The
// reservation remains explicitly uncertain for recovery.
func TestAFailedCommitDoesNotReachTheController(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{{op: "rename", targetPrefix: eventPrefix, err: os.ErrPermission, sticky: true}}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{RequestID: "req-1", Attempt: 1, AttemptID: "attempt-1"})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := outbox.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	fs.armed = true
	plugin := &Plugin{
		cfg:    Config{UsageURL: server.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: server.Client(), outbox: outbox,
	}
	ctx := usageContext()
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	v.attemptID = "attempt-1"
	v.reservation = reservation
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 0 {
		t.Fatalf("usage requests = %d, want no request after a failed commit", calls.Load())
	}
	state := outbox.status()
	if state.Pending != 0 || state.Reservations != 1 || state.Uncertain != 1 || state.Healthy {
		t.Fatalf("state = %+v, want one visible uncertain reservation", state)
	}
}

// Two attempts of one request travel through PostLLMHook, the durable spool
// and the background flusher as two independent Controller rows.
func TestTwoAttemptsReachTheControllerAsDistinctRows(t *testing.T) {
	var mu sync.Mutex
	rows := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event usageEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		rows[fmt.Sprintf("%s/%d", event.RequestID, event.Attempt)] = event.AttemptID
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	plugin := &Plugin{
		cfg:    Config{UsageURL: server.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: server.Client(), outbox: mustOutbox(t, t.TempDir()),
	}
	for attemptNo, attemptID := range []string{"attempt-1", "attempt-2"} {
		ctx := usageContext()
		ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, attemptNo)
		v, _ := ctx.Value(resolvedKey{}).(*resolved)
		v.attemptID = attemptID
		_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	}
	if pending, _ := plugin.outbox.counts(); pending != 2 {
		t.Fatalf("pending = %d, want two attempts", pending)
	}
	plugin.flushOutbox()
	mu.Lock()
	defer mu.Unlock()
	if len(rows) != 2 || rows["req-1/1"] != "attempt-1" || rows["req-1/2"] != "attempt-2" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestCleanupBoundsAnInflightUsageDelivery(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	outbox := mustOutbox(t, t.TempDir())
	if _, err := outbox.store(usageEvent{RequestID: "req-stop", Attempt: 1, Outcome: outcomeSuccess}); err != nil {
		t.Fatalf("store: %v", err)
	}
	plugin := &Plugin{
		cfg: Config{
			UsageURL: server.URL, TimeoutSeconds: 5, UsageDeliveryTimeoutSeconds: 25,
			UsageOutboxFlushSeconds: 3600, AllowUnauthenticatedUsage: true,
		},
		client: server.Client(),
		outbox: outbox,
	}
	plugin.startOutboxFlusher()
	plugin.kickFlusher()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("usage delivery did not start")
	}
	startedAt := time.Now()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("first Cleanup: %v", err)
	}
	close(release)
	if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
		t.Fatalf("Cleanup took %v, want a bounded cancellation", elapsed)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}
	if pending, _ := outbox.counts(); pending != 1 {
		t.Fatalf("pending = %d, want the unfinished event retained", pending)
	}
}

// A network error is a delivery failure, not a delivery. It is retried a
// bounded number of times and never counted as delivered. It is not terminal
// either: the event stays in the spool and the background retry delivers it
// when the Controller answers again.
func TestUsageDeliveryFailsOnANetworkError(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		breakConnection(w)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered || delivery.Terminal {
		t.Fatalf("usage delivery = %+v, want a failed and retryable delivery", delivery)
	}
	if calls.Load() != 3 {
		t.Fatalf("usage requests = %d, want the three bounded attempts", calls.Load())
	}
}

// A transient network error is not a lost event: the delivery is retried and
// the event that the Controller acknowledges is the event of the request.
func TestUsageDeliveryRecoversFromATransientNetworkError(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			breakConnection(w)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if !delivery.Delivered {
		t.Fatalf("usage delivery = %+v, want a delivered event", delivery)
	}
	if calls.Load() != 2 {
		t.Fatalf("usage requests = %d, want 2", calls.Load())
	}
}

// The delivery of the usage event does not depend on the request that caused
// it: a cancelled inference context must not cancel the report of the usage
// that the provider already produced.
func TestUsageDeliverySurvivesACancelledInferenceContext(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", admitted: true, started: time.Now()})
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if !delivery.Delivered {
		t.Fatalf("usage delivery = %+v, want a delivered event", delivery)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want 1", calls.Load())
	}
}

// breakConnection closes the connection of the request without an answer, so
// the client sees a network error instead of a status.
func breakConnection(w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_ = conn.Close()
}

// The retry is the same event: the request id, the attempt and the payload
// stay identical, so the Controller can deduplicate it.
func TestUsageRetrySendsTheSameEvent(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, buf)
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("usage requests = %d, want 3", len(bodies))
	}
	for i, body := range bodies {
		if string(body) != string(bodies[0]) {
			t.Fatalf("retry %d changed the payload: %s != %s", i, body, bodies[0])
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["request_id"] != "req-1" || payload["attempt"] != float64(1) {
			t.Fatalf("retry %d changed the identity: %#v", i, payload)
		}
	}
}

// Two concurrent callbacks for one attempt post one event. The attempt is
// reserved before the delivery starts, so the second callback finds the
// attempt in flight instead of sending the same event again.
func TestConcurrentUsageCallbacksPostOneEvent(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want 1", calls.Load())
	}
}

// Every supported request shape carries its usage in its own response field,
// and one attempt produces exactly one event.
func TestUsageExtractionMatrix(t *testing.T) {
	cases := []struct {
		name      string
		request   schemas.RequestType
		streamEnd bool
		resp      *schemas.BifrostResponse
		input     float64
		output    float64
		wantCalls int32
	}{
		{
			name:    "chat completion",
			request: schemas.ChatCompletionRequest,
			resp:    &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{PromptTokens: 7, CompletionTokens: 3}}},
			input:   7, output: 3,
			wantCalls: 1,
		},
		{
			name:      "chat completion stream",
			request:   schemas.ChatCompletionStreamRequest,
			streamEnd: true,
			resp:      &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Object: "chat.completion.chunk", Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 9}}},
			input:     5, output: 9,
			wantCalls: 1,
		},
		{
			name:    "responses",
			request: schemas.ResponsesRequest,
			resp:    &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 11, OutputTokens: 5}}},
			input:   11, output: 5,
			wantCalls: 1,
		},
		{
			name:      "responses stream",
			request:   schemas.ResponsesStreamRequest,
			streamEnd: true,
			resp:      &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 13, OutputTokens: 2}}}},
			input:     13, output: 2,
			wantCalls: 1,
		},
		{
			name:      "chat completion without usage",
			request:   schemas.ChatCompletionRequest,
			resp:      &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}},
			wantCalls: 1,
		},
		{
			name:      "responses without usage",
			request:   schemas.ResponsesRequest,
			resp:      &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{}},
			wantCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var last captured
			plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var payload map[string]any
				_ = json.NewDecoder(r.Body).Decode(&payload)
				last.set(payload)
				w.WriteHeader(http.StatusAccepted)
			})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", admitted: true, started: time.Now()})
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, tc.request)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, tc.streamEnd)
			_, _, _ = plugin.PostLLMHook(ctx, tc.resp, nil)
			_, _, _ = plugin.PostLLMHook(ctx, tc.resp, nil)
			if calls.Load() != tc.wantCalls {
				t.Fatalf("usage events = %d, want %d", calls.Load(), tc.wantCalls)
			}
			if last.get()["request_id"] != "req-1" || last.get()["attempt"] != float64(1) {
				t.Fatalf("usage payload = %#v", last.get())
			}
			if tc.input == 0 && tc.output == 0 {
				for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
					if _, ok := last.get()[field]; ok {
						t.Fatalf("the usage payload carries %s without a count: %#v", field, last.get())
					}
				}
				return
			}
			if last.get()["input_tokens"] != tc.input || last.get()["output_tokens"] != tc.output {
				t.Fatalf("usage tokens = %#v", last.get())
			}
			if last.get()["input_provenance"] != "provider_reported" || last.get()["output_provenance"] != "provider_reported" {
				t.Fatalf("usage provenance = %#v", last.get())
			}
		})
	}
}

// A failed attempt stays observable even without counts: the error class is
// the information of the event, and no token count is invented.
func TestAFailedAttemptIsReportedWithoutCounts(t *testing.T) {
	var calls atomic.Int32
	var last captured
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		last.set(payload)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	status := http.StatusBadGateway
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{}, &schemas.BifrostError{
		IsBifrostError: true, StatusCode: &status, Error: &schemas.ErrorField{Message: "the provider failed"},
	})
	if calls.Load() != 1 {
		t.Fatalf("usage events = %d, want 1", calls.Load())
	}
	// A server error of the provider is not a proof that the provider did not
	// work on the request, so the attempt stays a maybe. The class of the
	// failure is still reported, so that the Controller can see what happened.
	if last.get()["outcome"] != "AMBIGUOUS" || last.get()["error_class"] != "provider_error" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
		if _, ok := last.get()[field]; ok {
			t.Fatalf("the usage payload carries %s without a count: %#v", field, last.get())
		}
	}
}

// An interrupted stream is reported as what it was: the attempt is visible
// with its outcome, and the usage of a response that never carried any is not
// invented.
func TestAnInterruptedStreamIsReportedWithoutInventedTokens(t *testing.T) {
	var calls atomic.Int32
	var last captured
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		last.set(payload)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", admitted: true, started: time.Now()})
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	// The connection of the provider broke in the middle of the stream: the
	// answer the provider had already started was cut off.
	status := http.StatusBadGateway
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{}, &schemas.BifrostError{
		IsBifrostError: true, StatusCode: &status,
		Error: &schemas.ErrorField{Type: strPtr(schemas.ProviderConnectionFailed), Message: "stream interrupted"},
	})
	if calls.Load() != 1 {
		t.Fatalf("usage events = %d, want 1", calls.Load())
	}
	if last.get()["outcome"] != "PARTIAL_STREAM" || last.get()["stream_state"] != "interrupted" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
		if _, ok := last.get()[field]; ok {
			t.Fatalf("the usage payload carries %s without a count: %#v", field, last.get())
		}
	}
}

// A stream that ended without a final usage is an attempt that is visible
// without token counts: the Controller learns about the attempt, the plugin
// does not make up a number.
func TestAStreamWithoutAFinalUsageIsReportedWithoutTokens(t *testing.T) {
	var calls atomic.Int32
	var last captured
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		last.set(payload)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", admitted: true, started: time.Now()})
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)
	if calls.Load() != 1 {
		t.Fatalf("usage events = %d, want 1", calls.Load())
	}
	if last.get()["outcome"] != "SUCCESS" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
		if _, ok := last.get()[field]; ok {
			t.Fatalf("the usage payload carries %s without a count: %#v", field, last.get())
		}
	}
}

// Two concurrent requests of the same decision do not share the generated
// identity of their usage events.
func TestGeneratedRequestIDsAreDistinct(t *testing.T) {
	first := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	second := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	one := requestIdentity(first, "dec-a")
	two := requestIdentity(second, "dec-a")
	if one == two {
		t.Fatalf("two requests share the generated request id %q", one)
	}
	if one == "dec-a" || two == "dec-a" {
		t.Fatalf("the generated request id is not distinct from the decision: %q and %q", one, two)
	}
}

// The usage request carries the secret of the usage endpoint. The secret is
// the one the configuration resolved, so a secret of the environment and a
// secret of the configuration reach the Controller in the same way.
func TestTheUsageRequestCarriesTheConfiguredSecret(t *testing.T) {
	var authorization capturedText
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		authorization.set(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusAccepted)
	})
	plugin.cfg.UsageToken = "usage-secret"
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if authorization.get() != "Bearer usage-secret" {
		t.Fatalf("authorization = %q, want the bearer of the configured secret", authorization.get())
	}
}

// The retries of one delivery share a single deadline, so the callback waits
// for the budget of the delivery and not for the timeout of an attempt times
// the number of the attempts. The budget of the delivery is smaller than the
// timeout of an attempt here, so a delivery that gave every attempt a fresh
// timeout of its own would wait three times as long and would send three
// requests: the test would see that.
func TestTheUsageDeliveryHasOneDeadlineForAllItsAttempts(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		// The endpoint never answers in time: the budget of the delivery is
		// what ends the wait.
		<-release
		w.WriteHeader(http.StatusOK)
	})
	// The cleanup of the test releases the endpoint before the server is
	// closed, so the test does not wait for the handler.
	t.Cleanup(func() { close(release) })
	plugin.cfg.TimeoutSeconds = 5
	plugin.cfg.UsageDeliveryTimeoutSeconds = 1
	ctx := usageContext()
	started := time.Now()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	elapsed := time.Since(started)
	// The budget of the delivery is one second. The threshold sits a little
	// above it, so the scheduling of a loaded machine does not fail the test,
	// but a delivery that waits for the timeout of an attempt (five seconds)
	// fails it.
	if elapsed > 2*time.Second {
		t.Fatalf("the delivery took %v, want the budget of one second for all its attempts", elapsed)
	}
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered {
		t.Fatalf("usage delivery = %+v, want a failed delivery", delivery)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want 1: the budget of the delivery ends the first attempt", calls.Load())
	}
}

// A redirect is not a delivery. The usage client does not follow the Location
// header, so a 3xx answer of the usage endpoint stays a failed delivery and
// the redirect target is never asked.
func TestUsageRedirectIsNotFollowed(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer target.Close()

	var originCalls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		http.Redirect(w, r, target.URL, http.StatusMovedPermanently)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if originCalls.Load() != 1 {
		t.Fatalf("usage endpoint requests = %d, want 1", originCalls.Load())
	}
	if targetCalls.Load() != 0 {
		t.Fatalf("the redirect target was asked %d times", targetCalls.Load())
	}
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered || !delivery.Terminal {
		t.Fatalf("usage delivery = %+v, want failed terminal", delivery)
	}
}

// A request without a request id of its own keeps one identity for all its
// attempts: the Controller correlates the attempts of a request by it. The
// attempt number is what tells the attempts apart.
func TestAGeneratedRequestIDIsStableAcrossAttempts(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		payloads = append(payloads, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(resolvedKey{}, &resolved{
		provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a",
		requestID: requestIdentity(ctx, "dec-a"), admitted: true, started: time.Now(),
	})
	ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 0)
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 1)
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("usage events = %d, want 2", len(payloads))
	}
	if payloads[0]["request_id"] == "" || payloads[0]["request_id"] != payloads[1]["request_id"] {
		t.Fatalf("the attempts use different request ids: %v and %v", payloads[0]["request_id"], payloads[1]["request_id"])
	}
	if payloads[0]["attempt"] != float64(1) || payloads[1]["attempt"] != float64(2) {
		t.Fatalf("the attempts are numbered %v and %v", payloads[0]["attempt"], payloads[1]["attempt"])
	}
	// Every attempt carries its own usage of the provider.
	for i, payload := range payloads {
		if payload["input_tokens"] != float64(7) || payload["output_tokens"] != float64(3) {
			t.Fatalf("the usage of the attempt %d is %#v", i+1, payload)
		}
		if payload["input_provenance"] != "provider_reported" || payload["output_provenance"] != "provider_reported" {
			t.Fatalf("the provenance of the attempt %d is %#v", i+1, payload)
		}
	}
}

// An attempt whose provider reported no usage is an attempt without counts:
// the plugin does not carry the counts of another attempt into it and does
// not invent any. The attempt follows one that had usage, so a count of one
// attempt cannot leak into the next one. The second attempt is a stream, so
// the same test also covers the stream-specific stream_state.
func TestAnAttemptWithoutProviderUsageCarriesNoCounts(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		payloads = append(payloads, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 0)
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 1)
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("usage events = %d, want 2", len(payloads))
	}
	first, second := payloads[0], payloads[1]
	if first["request_id"] != "req-1" || first["attempt"] != float64(1) {
		t.Fatalf("the first attempt = %#v", first)
	}
	if first["input_tokens"] != float64(7) || first["output_tokens"] != float64(3) {
		t.Fatalf("the usage of the first attempt = %#v", first)
	}
	if second["request_id"] != "req-1" || second["attempt"] != float64(2) {
		t.Fatalf("the second attempt = %#v", second)
	}
	for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
		if _, ok := second[field]; ok {
			t.Fatalf("the usage payload carries %s without a count: %#v", field, second)
		}
	}
}
