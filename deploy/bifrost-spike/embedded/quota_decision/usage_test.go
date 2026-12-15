package quota_decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func newUsagePlugin(t *testing.T, handler http.HandlerFunc) (*Plugin, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Plugin{
		cfg:    Config{UsageURL: srv.URL, TimeoutSeconds: 1, AllowUnauthenticatedUsage: true},
		client: srv.Client(),
	}, srv
}

func usageContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	// The attempt was admitted: only an attempt that was allowed to reach a
	// provider is reported.
	ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", sessionID: "sess-a", admitted: true, started: time.Now()})
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-1")
	return ctx
}

func TestAPreDispatchUnsupportedOperationIsNotReported(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	outbox, err := openUsageOutbox(t.TempDir(), 10, 1<<20)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	reservation, err := outbox.reserve(usageEvent{
		RequestID: "req-1", Attempt: 1, AttemptID: "attempt-1",
		DecisionID: "dec-a", Provider: "stub-account-a", Model: "anything",
	})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := outbox.arm(reservation); err != nil {
		t.Fatalf("arm: %v", err)
	}
	plugin.outbox = outbox
	ctx := usageContext()
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	v.reservation = reservation
	_, _, _ = plugin.PostLLMHook(ctx, nil, &schemas.BifrostError{
		Error: &schemas.ErrorField{
			Code:    strPtr(unsupportedOperationCode),
			Message: "embeddings is not supported",
		},
	})
	if calls.Load() != 0 {
		t.Fatalf("usage requests = %d, want no request for an attempt that never reached a provider", calls.Load())
	}
	state := outbox.status()
	if state.Reservations != 0 || state.Pending != 0 {
		t.Fatalf("state = %+v, want the reservation released and no usage event", state)
	}
	if v.reservation != "" {
		t.Fatalf("reservation = %q, want it released", v.reservation)
	}
	if notDispatched(&schemas.BifrostError{
		StatusCode: intPtr(http.StatusBadRequest),
		Error: &schemas.ErrorField{
			Code:    strPtr(unsupportedOperationCode),
			Message: "the provider answered unsupported_operation",
		},
	}) {
		t.Fatal("an upstream error with an HTTP status is not a pre-dispatch refusal")
	}
}

func chatUsageResponse() *schemas.BifrostResponse {
	return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{PromptTokens: 7, CompletionTokens: 3}}}
}

// The outcome of a failed attempt tells the Controller whether the provider
// may have served the request. A failure of the transport after the dispatch
// leaves that unknown, so it is ambiguous: it is never reported as a failure
// before the first token, which would claim that the provider served nothing.
func TestTheOutcomeOfAFailureTellsWhatIsKnown(t *testing.T) {
	cases := []struct {
		name        string
		err         *schemas.BifrostError
		wantOutcome string
		wantClass   string
	}{
		{
			name: "the connection broke after the request was sent",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusBadGateway),
				Error:      &schemas.ErrorField{Type: strPtr(schemas.ProviderConnectionFailed), Message: "connection reset by peer"},
			},
			wantOutcome: outcomeAmbiguous,
			wantClass:   classNetwork,
		},
		{
			name: "the provider did not answer in time",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusGatewayTimeout),
				Error:      &schemas.ErrorField{Type: strPtr(schemas.RequestTimedOut), Message: "the provider timed out"},
			},
			wantOutcome: outcomeAmbiguous,
			wantClass:   classTimeout,
		},
		{
			name: "the provider failed with a server error",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusInternalServerError),
				Error:      &schemas.ErrorField{Message: "the provider failed"},
			},
			// A server error is not a proof that the provider did not work on
			// the request: it may have served it partly and failed afterwards.
			// The attempt stays a maybe, so that the spend of an attempt that
			// really happened is not hidden.
			wantOutcome: outcomeAmbiguous,
			wantClass:   classProviderError,
		},
		{
			name: "the provider refused the request with a client error",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusUnauthorized),
				Error:      &schemas.ErrorField{Message: "the credential was refused"},
			},
			wantOutcome: outcomeFailedBeforeFirstToken,
			wantClass:   classAuth,
		},
		{
			name: "the provider refused the request",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusBadRequest),
				Error:      &schemas.ErrorField{Message: "the request was malformed"},
			},
			wantOutcome: outcomeFailedBeforeFirstToken,
			wantClass:   classInvalidRequest,
		},
		{
			name: "the caller stopped the attempt",
			err: &schemas.BifrostError{
				Error: &schemas.ErrorField{Type: strPtr(schemas.RequestCancelled), Message: "the request was cancelled"},
			},
			wantOutcome: outcomeCancelled,
			wantClass:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, streamState, class := classify(tc.err, false, false)
			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q", outcome, tc.wantOutcome)
			}
			if class != tc.wantClass {
				t.Fatalf("error class = %q, want %q", class, tc.wantClass)
			}
			if streamState != "not_streamed" {
				t.Fatalf("stream state = %q, want not_streamed", streamState)
			}
		})
	}
}

// A server error of the provider is an answer, and an answer is not a proof
// that the provider did not work on the request: the provider may have served
// it partly and failed afterwards. Such an attempt is ambiguous, and it is
// never reported as a failure before the first token, which would claim that
// the provider served nothing and hide the spend of the attempt.
func TestAServerErrorIsNeverAProvenRefusal(t *testing.T) {
	for _, status := range []int{
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	} {
		err := &schemas.BifrostError{
			StatusCode: intPtr(status),
			Error:      &schemas.ErrorField{Message: "the provider failed"},
		}
		outcome, streamState, class := classify(err, false, false)
		if outcome != outcomeAmbiguous {
			t.Fatalf("the outcome of the status %d is %q, want %q", status, outcome, outcomeAmbiguous)
		}
		if outcome == outcomeFailedBeforeFirstToken {
			t.Fatalf("the status %d is reported as a proven refusal", status)
		}
		if streamState != "not_streamed" {
			t.Fatalf("the stream state of the status %d is %q, want not_streamed", status, streamState)
		}
		if class == "" {
			t.Fatalf("the status %d is reported without an error class", status)
		}
	}
}

// Only a status that the contract of the provider names is a proof that the
// provider refused the request before it worked on it. Every other status of
// the provider is a maybe, because an unknown client error may follow work
// that was already done, and a server error certainly may.
//
// The accounting depends on this: a status that is reported as a proven
// refusal tells the Controller that the attempt cost nothing, and a wrong
// answer there hides a spend that really happened.
func TestOnlyTheStatusesOfTheProviderContractAreProvenRefusals(t *testing.T) {
	cases := []struct {
		status      int
		wantOutcome string
		wantClass   string
	}{
		{status: http.StatusBadRequest, wantOutcome: outcomeFailedBeforeFirstToken, wantClass: classInvalidRequest},
		{status: http.StatusUnauthorized, wantOutcome: outcomeFailedBeforeFirstToken, wantClass: classAuth},
		{status: http.StatusForbidden, wantOutcome: outcomeFailedBeforeFirstToken, wantClass: classAuth},
		// A rate limit is not a proof that the provider refused the request
		// before it worked on it: the documentation of the provider asks for a
		// retry with a backoff and says nothing about the billing of the
		// attempt, so it stays ambiguous.
		{status: http.StatusTooManyRequests, wantOutcome: outcomeAmbiguous, wantClass: classRateLimited},
		{status: http.StatusRequestTimeout, wantOutcome: outcomeAmbiguous, wantClass: classInvalidRequest},
		{status: http.StatusConflict, wantOutcome: outcomeAmbiguous, wantClass: classInvalidRequest},
		{status: 499, wantOutcome: outcomeAmbiguous, wantClass: classInvalidRequest},
		{status: http.StatusPaymentRequired, wantOutcome: outcomeAmbiguous, wantClass: classInvalidRequest},
		{status: http.StatusInternalServerError, wantOutcome: outcomeAmbiguous, wantClass: classProviderError},
		{status: http.StatusBadGateway, wantOutcome: outcomeAmbiguous, wantClass: classProviderError},
		{status: http.StatusServiceUnavailable, wantOutcome: outcomeAmbiguous, wantClass: classProviderError},
		{status: http.StatusGatewayTimeout, wantOutcome: outcomeAmbiguous, wantClass: classTimeout},
	}
	for _, tc := range cases {
		name := strconv.Itoa(tc.status)
		t.Run(name, func(t *testing.T) {
			err := &schemas.BifrostError{
				StatusCode: intPtr(tc.status),
				Error:      &schemas.ErrorField{Message: "the provider answered with an error"},
			}
			outcome, streamState, class := classify(err, false, false)
			if outcome != tc.wantOutcome {
				t.Fatalf("the outcome of the status %d is %q, want %q", tc.status, outcome, tc.wantOutcome)
			}
			if streamState != "not_streamed" {
				t.Fatalf("the stream state of the status %d is %q, want not_streamed", tc.status, streamState)
			}
			if class != tc.wantClass {
				t.Fatalf("the error class of the status %d is %q, want %q", tc.status, class, tc.wantClass)
			}
		})
	}
}

// A stream that ends with an error is classified by the error itself, not by
// the fact that the request was a stream. The gateway marks the end of a
// stream when the request fails, so the indicator alone would call every
// refusal of a streaming request a partial answer: a refusal that the
// provider answered before it streamed anything would be reported as a
// delivered part of an answer, and the Controller would account a spend that
// never happened.
func TestTheOutcomeOfAStreamingFailureIsTheOutcomeOfTheError(t *testing.T) {
	cases := []struct {
		name          string
		err           *schemas.BifrostError
		streamStarted bool
		wantOutcome   string
		wantClass     string
		wantState     string
	}{
		{
			name: "the provider refused the request with a rate limit",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusTooManyRequests),
				Error:      &schemas.ErrorField{Message: "the provider is rate limited"},
			},
			wantOutcome: outcomeAmbiguous,
			wantClass:   classRateLimited,
			wantState:   "not_streamed",
		},
		{
			name: "the provider refused the request with a client error",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusBadRequest),
				Error:      &schemas.ErrorField{Message: "the request was malformed"},
			},
			wantOutcome: outcomeFailedBeforeFirstToken,
			wantClass:   classInvalidRequest,
			wantState:   "not_streamed",
		},
		{
			name: "the provider failed with a server error",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusInternalServerError),
				Error:      &schemas.ErrorField{Message: "the provider failed"},
			},
			wantOutcome: outcomeAmbiguous,
			wantClass:   classProviderError,
			wantState:   "not_streamed",
		},
		{
			name: "the connection broke in the middle of the stream",
			err: &schemas.BifrostError{
				StatusCode: intPtr(http.StatusBadGateway),
				Error:      &schemas.ErrorField{Type: strPtr(schemas.ProviderConnectionFailed), Message: "the connection broke"},
			},
			streamStarted: true,
			wantOutcome:   outcomePartialStream,
			wantClass:     classNetwork,
			wantState:     "interrupted",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, streamState, class := classify(tc.err, true, tc.streamStarted)
			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q", outcome, tc.wantOutcome)
			}
			if class != tc.wantClass {
				t.Fatalf("error class = %q, want %q", class, tc.wantClass)
			}
			if streamState != tc.wantState {
				t.Fatalf("stream state = %q, want %q", streamState, tc.wantState)
			}
		})
	}
}

// The terminal indicator says that the attempt ended; it does not say that a
// chunk reached the caller. The request-scoped lifecycle records actual chunk
// callbacks, so cancellation, timeout and network failures before the first
// chunk do not claim an interrupted stream.
func TestStreamLifecycleTracksActualChunks(t *testing.T) {
	cancelled := &schemas.BifrostError{Error: &schemas.ErrorField{Type: strPtr(schemas.RequestCancelled), Message: "cancelled"}}
	timedOut := &schemas.BifrostError{Error: &schemas.ErrorField{Type: strPtr(schemas.RequestTimedOut), Message: "timed out"}}
	network := &schemas.BifrostError{
		StatusCode: intPtr(http.StatusBadGateway),
		Error:      &schemas.ErrorField{Type: strPtr(schemas.ProviderConnectionFailed), Message: "connection failed"},
	}
	cases := []struct {
		name         string
		chunkSeen    bool
		finalResp    *schemas.BifrostResponse
		finalErr     *schemas.BifrostError
		wantOutcome  string
		wantState    string
		wantClass    string
		wantClassSet bool
	}{
		{name: "cancellation before the first chunk", finalErr: cancelled, wantOutcome: outcomeCancelled, wantState: "not_streamed"},
		{name: "cancellation after a chunk", chunkSeen: true, finalErr: cancelled, wantOutcome: outcomeCancelled, wantState: "interrupted"},
		{name: "timeout before the first chunk", finalErr: timedOut, wantOutcome: outcomeAmbiguous, wantState: "not_streamed", wantClass: classTimeout, wantClassSet: true},
		{name: "timeout after a chunk", chunkSeen: true, finalErr: timedOut, wantOutcome: outcomeAmbiguous, wantState: "interrupted", wantClass: classTimeout, wantClassSet: true},
		{name: "network failure before the first chunk", finalErr: network, wantOutcome: outcomeAmbiguous, wantState: "not_streamed", wantClass: classNetwork, wantClassSet: true},
		{name: "network failure after a chunk", chunkSeen: true, finalErr: network, wantOutcome: outcomePartialStream, wantState: "interrupted", wantClass: classNetwork, wantClassSet: true},
		{
			name:        "successful stream",
			chunkSeen:   true,
			finalResp:   &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}},
			wantOutcome: outcomeSuccess,
			wantState:   "complete",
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
			ctx := usageContext()
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
			if tc.chunkSeen {
				_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)
			}
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			resp := tc.finalResp
			if resp == nil {
				resp = &schemas.BifrostResponse{}
			}
			_, _, _ = plugin.PostLLMHook(ctx, resp, tc.finalErr)
			if calls.Load() != 1 {
				t.Fatalf("usage events = %d, want 1", calls.Load())
			}
			if last.get()["outcome"] != tc.wantOutcome || last.get()["stream_state"] != tc.wantState {
				t.Fatalf("usage payload = %#v", last.get())
			}
			class, ok := last.get()["error_class"]
			if ok != tc.wantClassSet {
				t.Fatalf("error class presence = %v, want %v in %#v", ok, tc.wantClassSet, last.get())
			}
			if tc.wantClassSet && class != tc.wantClass {
				t.Fatalf("error class = %v, want %q", class, tc.wantClass)
			}
		})
	}
}

// The outcome and the error class of an event are the vocabulary of the
// Controller: a value outside of it is refused there, and the event of the
// attempt is lost with it.
func TestTheOutcomesAndClassesAreTheOnesOfTheController(t *testing.T) {
	outcomes := map[string]bool{
		outcomeSuccess: true, outcomePartialStream: true, outcomeAmbiguous: true,
		outcomeCancelled: true, outcomeFailedBeforeFirstToken: true,
	}
	classes := map[string]bool{
		classTimeout: true, classRateLimited: true, classAuth: true,
		classInvalidRequest: true, classProviderError: true, classNetwork: true,
		classUnknown: true,
	}
	failures := []*schemas.BifrostError{
		{StatusCode: intPtr(http.StatusBadGateway), Error: &schemas.ErrorField{Type: strPtr(schemas.ProviderConnectionFailed)}},
		{StatusCode: intPtr(http.StatusGatewayTimeout), Error: &schemas.ErrorField{Type: strPtr(schemas.RequestTimedOut)}},
		{StatusCode: intPtr(http.StatusTooManyRequests)},
		{StatusCode: intPtr(http.StatusUnauthorized)},
		{StatusCode: intPtr(http.StatusInternalServerError)},
		{StatusCode: intPtr(http.StatusBadRequest)},
		{Error: &schemas.ErrorField{Type: strPtr(schemas.RequestCancelled)}},
		{},
	}
	for _, err := range failures {
		outcome, _, class := classify(err, false, false)
		if !outcomes[outcome] {
			t.Fatalf("the outcome %q of %v is not one of the outcomes of the Controller", outcome, err)
		}
		if class != "" && !classes[class] {
			t.Fatalf("the error class %q of %v is not one of the classes of the Controller", class, err)
		}
	}
}

func TestUsageDeliveryRetriesUntilAccepted(t *testing.T) {
	var calls atomic.Int32
	var last captured
	var plugin *Plugin
	plugin, _ = newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		last.set(body)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	ctx := usageContext()
	if _, _, err := plugin.PostLLMHook(ctx, chatUsageResponse(), nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("usage requests = %d, want 3", calls.Load())
	}
	if last.get()["request_id"] != "req-1" || last.get()["attempt"] != float64(1) || last.get()["source"] != "bifrost.quota_decision" || last.get()["decision_id"] != "dec-a" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	if last.get()["input_tokens"] != float64(7) || last.get()["output_tokens"] != float64(3) {
		t.Fatalf("usage tokens = %#v", last.get())
	}
	if last.get()["input_provenance"] != "provider_reported" || last.get()["output_provenance"] != "provider_reported" {
		t.Fatalf("usage provenance = %#v", last.get())
	}
	// A delivered attempt is not reported again.
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 3 {
		t.Fatalf("usage requests after duplicate callback = %d, want 3", calls.Load())
	}
}

func TestUsageDeliveryFailureIsNotMarkedDelivered(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 3 {
		t.Fatalf("usage attempts = %d, want 3", calls.Load())
	}
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered || delivery.Terminal {
		t.Fatalf("usage delivery = %+v, want a failed and retryable delivery", delivery)
	}
}

func TestUsageDeliverySurvivesCanceledInferenceContext(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	ctx.SetValue(resolvedKey{}, &resolved{provider: "stub-account-a", model: "anything", decisionID: "dec-a", admitted: true, started: time.Now()})
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-canceled")
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 1 {
		t.Fatalf("canceled inference usage requests = %d, want 1", calls.Load())
	}
}

func TestUsageExtractsResponsesUsage(t *testing.T) {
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
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Usage: &schemas.ResponsesResponseUsage{InputTokens: 11, OutputTokens: 5},
	}}
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	if calls.Load() != 1 {
		t.Fatalf("responses usage events = %d, want 1", calls.Load())
	}
	if last.get()["input_tokens"] != float64(11) || last.get()["output_tokens"] != float64(5) {
		t.Fatalf("responses usage = %#v", last.get())
	}
	if last.get()["input_provenance"] != "provider_reported" || last.get()["output_provenance"] != "provider_reported" {
		t.Fatalf("responses usage provenance = %#v", last.get())
	}
}

func TestUsageExtractsResponsesStreamUsageOnce(t *testing.T) {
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
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	resp := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 13, OutputTokens: 2}},
	}}
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	if calls.Load() != 1 {
		t.Fatalf("stream usage events = %d, want 1", calls.Load())
	}
	if last.get()["stream_state"] != "complete" || last.get()["input_tokens"] != float64(13) {
		t.Fatalf("stream usage = %#v", last.get())
	}
}

func TestUsageConflictIsAcceptedAsDuplicate(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 1 {
		t.Fatalf("conflict usage attempts = %d, want 1", calls.Load())
	}
	// A conflict means the Controller already holds the event: the attempt
	// is on record, so the delivery is a success for the accounting and not
	// a loss.
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if !delivery.Delivered || delivery.Terminal {
		t.Fatalf("conflict delivery = %+v, want delivered and not terminal", delivery)
	}
}

func TestUsageExtractsChatStreamUsage(t *testing.T) {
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
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ChatCompletionStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Object: "chat.completion.chunk",
		Usage:  &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 9},
	}}
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	_, _, _ = plugin.PostLLMHook(ctx, resp, nil)
	if calls.Load() != 1 {
		t.Fatalf("chat stream usage events = %d, want 1", calls.Load())
	}
	if last.get()["input_tokens"] != float64(5) || last.get()["output_tokens"] != float64(9) {
		t.Fatalf("chat stream usage = %#v", last.get())
	}
	if last.get()["outcome"] != "SUCCESS" || last.get()["stream_state"] != "complete" {
		t.Fatalf("chat stream outcome = %#v", last.get())
	}
}

// A successful attempt of a request that is not a stream and that the
// provider reported without any usage is still an attempt. It produces one
// event without token counts or provenance.
func TestUsageWithoutProviderCountsRecordsTheAttempt(t *testing.T) {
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
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}, nil)
	if calls.Load() != 1 {
		t.Fatalf("usage events = %d, want 1 for an attempt without counts", calls.Load())
	}
	if last.get()["outcome"] != "SUCCESS" || last.get()["stream_state"] != "not_streamed" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	for _, field := range []string{"input_tokens", "output_tokens", "input_provenance", "output_provenance"} {
		if _, ok := last.get()[field]; ok {
			t.Fatalf("usage payload carries %s without a count: %#v", field, last.get())
		}
	}
}

// A stream that ended without a usage stays observable: the attempt is
// reported and no token count is invented. The event of a stream is the only
// place where the end of the stream is visible.
func TestUsageWithoutProviderCountsOfAStreamRecordsTheAttempt(t *testing.T) {
	var last captured
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		last.set(payload)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)
	// A second callback of the same attempt does not report it again.
	_, _, _ = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}, nil)
	if calls.Load() != 1 {
		t.Fatalf("usage events = %d, want 1", calls.Load())
	}
	if last.get()["request_id"] != "req-1" || last.get()["attempt"] != float64(1) || last.get()["outcome"] != "SUCCESS" {
		t.Fatalf("usage payload = %#v", last.get())
	}
	if _, ok := last.get()["input_tokens"]; ok {
		t.Fatalf("usage payload invented token counts: %#v", last.get())
	}
	if _, ok := last.get()["input_provenance"]; ok {
		t.Fatalf("usage payload claimed a provenance without a count: %#v", last.get())
	}
}

// A Controller that never answers must not block the request and must not be
// reported as a delivery.
func TestUsageDeliveryTimesOut(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(3 * time.Second)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	started := time.Now()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the usage delivery took %s, want a bounded number of timeouts", elapsed)
	}
	if calls.Load() != 3 {
		t.Fatalf("usage attempts = %d, want 3", calls.Load())
	}
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if delivery.Delivered || delivery.Terminal {
		t.Fatalf("usage delivery = %+v, want a failed and retryable delivery", delivery)
	}
}

// A duplicate report for the same attempt is a success at the Controller:
// the identity makes the retry safe.
func TestUsageDuplicateDeliveryIsAccepted(t *testing.T) {
	var calls atomic.Int32
	plugin, _ := newUsagePlugin(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := usageContext()
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	delivery, _ := ctx.Value(usageDeliveryKey{}).(usageDelivery)
	if !delivery.Delivered {
		t.Fatalf("usage delivery = %+v, want delivered", delivery)
	}
	// The same attempt is not reported twice by this gateway.
	_, _, _ = plugin.PostLLMHook(ctx, chatUsageResponse(), nil)
	if calls.Load() != 1 {
		t.Fatalf("usage requests = %d, want 1", calls.Load())
	}
}
