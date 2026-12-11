package quota_decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	}{
		{"ok", http.StatusOK, 1, true},
		{"accepted", http.StatusAccepted, 1, true},
		{"no content", http.StatusNoContent, 1, true},
		{"redirect", http.StatusMovedPermanently, 1, false},
		{"conflict", http.StatusConflict, 1, false},
		{"unauthorized", http.StatusUnauthorized, 1, false},
		{"too many requests", http.StatusTooManyRequests, 3, false},
		{"server error", http.StatusInternalServerError, 3, false},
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
			if !tc.wantDelivered && !delivery.Terminal {
				t.Fatalf("usage delivery = %+v, want a terminal failure", delivery)
			}
		})
	}
}

// A network error is a delivery failure, not a delivery. It is retried a
// bounded number of times and never counted as delivered.
func TestUsageDeliveryFailsOnANetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	url := srv.URL
	srv.Close()
	plugin := &Plugin{
		cfg:    Config{UsageURL: url, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: &http.Client{Timeout: time.Second},
	}
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered || !delivery.Terminal {
		t.Fatalf("usage delivery = %+v, want failed terminal", delivery)
	}
}

// The retry is the same event: the request id, the attempt and the payload
// stay identical, so the Controller can deduplicate it.
func TestUsageRetrySendsTheSameEvent(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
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
		counted   bool
	}{
		{
			name:    "chat completion",
			request: schemas.ChatCompletionRequest,
			resp:    &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{PromptTokens: 7, CompletionTokens: 3}}},
			input:   7, output: 3, counted: true,
		},
		{
			name:      "chat completion stream",
			request:   schemas.ChatCompletionStreamRequest,
			streamEnd: true,
			resp:      &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Object: "chat.completion.chunk", Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 9}}},
			input:     5, output: 9, counted: true,
		},
		{
			name:    "responses",
			request: schemas.ResponsesRequest,
			resp:    &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 11, OutputTokens: 5}}},
			input:   11, output: 5, counted: true,
		},
		{
			name:      "responses stream",
			request:   schemas.ResponsesStreamRequest,
			streamEnd: true,
			resp:      &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 13, OutputTokens: 2}}}},
			input:     13, output: 2, counted: true,
		},
		{
			name:    "chat completion without usage",
			request: schemas.ChatCompletionRequest,
			resp:    &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}},
			counted: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var last map[string]any
			plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_ = json.NewDecoder(r.Body).Decode(&last)
				w.WriteHeader(http.StatusAccepted)
			})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", started: time.Now()})
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, tc.request)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, tc.streamEnd)
			_, _, _ = plugin.PostLLMHook(ctx, tc.resp, nil)
			_, _, _ = plugin.PostLLMHook(ctx, tc.resp, nil)
			if calls.Load() != 1 {
				t.Fatalf("usage events = %d, want 1", calls.Load())
			}
			if last["request_id"] != "req-1" || last["attempt"] != float64(1) {
				t.Fatalf("usage payload = %#v", last)
			}
			if tc.counted {
				if last["input_tokens"] != tc.input || last["output_tokens"] != tc.output {
					t.Fatalf("usage tokens = %#v", last)
				}
				if last["input_provenance"] != "provider_reported" || last["output_provenance"] != "provider_reported" {
					t.Fatalf("usage provenance = %#v", last)
				}
				return
			}
			if _, ok := last["input_tokens"]; ok {
				t.Fatalf("usage payload invented token counts: %#v", last)
			}
		})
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
		requestID: requestIdentity(ctx, "dec-a"), started: time.Now(),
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
}
