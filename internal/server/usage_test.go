package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

const testToken = "secret-token"

// memSink records what the handler tried to persist, keeping store semantics
// out of these tests: dedup is the store's job and is asserted there.
type memSink struct {
	mu      sync.Mutex
	records []store.UsageRecord
	err     error
}

// SaveUsageRecordInserted stores every report as a new observation: this sink
// has no identity of its own, so it cannot deduplicate the way the store does.
func (m *memSink) SaveUsageRecordInserted(_ context.Context, u store.UsageRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	m.records = append(m.records, u)
	return true, nil
}

func post(t *testing.T, srv *Server, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// The route is a write into the database, so an unset token must refuse rather
// than serve unauthenticated.
func TestUsageRequiresToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string // configured
		send  string // presented
		want  int
	}{
		{"no token configured", "", testToken, http.StatusUnauthorized},
		{"no token presented", testToken, "", http.StatusUnauthorized},
		{"wrong token", testToken, "other", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &memSink{}
			srv := New(nil, Options{Usage: sink, AuthToken: tc.token})
			w := post(t, srv, tc.send, `{"provider":"minimax"}`)
			assert.Equal(t, tc.want, w.Code)
			assert.Empty(t, sink.records, "stored %d records for a rejected report", len(sink.records))
		})
	}
}

func TestUsageAcceptsProviderReportedAttempt(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{
		"request_id": "req-1",
		"attempt": 2,
		"provider": "minimax",
		"model": "MiniMax-M2.7",
		"input_tokens": 120,
		"output_tokens": 0,
		"provenance": "reported",
		"source": "litellm.callback",
		"outcome": "PARTIAL_STREAM",
		"decision_id": "dec-9"
	}`)
	assert.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)
	require.Len(t, sink.records, 1)
	got := sink.records[0]
	assert.Equal(t, "req-1", got.RequestID)
	assert.Equal(t, 2, got.Attempt)
	assert.Equal(t, "dec-9", got.DecisionID)
	assert.Equal(t, store.TokenReportedLegacy, got.InputProvenance)
	assert.Equal(t, store.OutcomePartialStream, got.Outcome)
	// A reported zero must survive as zero, not become "missing".
	require.NotNil(t, got.OutputTokens, "output_tokens = %v, want a reported 0", got.OutputTokens)
	assert.Equal(t, 0, *got.OutputTokens)
	assert.False(t, got.ObservedAt.IsZero(), "observed_at was left unset: the arrival time must be recorded")
}

// Missing usage is unknown, never zero, and a missing outcome is UNKNOWN.
func TestUsageKeepsMissingValuesUnknown(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{"provider":"minimax","provenance":"estimated","source":"agent"}`)
	assert.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)
	require.Len(t, sink.records, 1)
	got := sink.records[0]
	assert.Nil(t, got.InputTokens, "tokens = %v/%v, want both unknown", got.InputTokens, got.OutputTokens)
	assert.Nil(t, got.OutputTokens, "tokens = %v/%v, want both unknown", got.InputTokens, got.OutputTokens)
	assert.Equal(t, store.OutcomeUnknown, got.Outcome, "outcome = %q, want UNKNOWN when the reporter did not say", got.Outcome)
	assert.Equal(t, 0, got.Attempt, "attempt = %d, want 0 (the store maps it to the first attempt)", got.Attempt)
}

// A caller sending a prompt or a conversation body must fail loudly instead of
// having the field silently dropped and its content lost.
func TestUsageRejectsUnknownFields(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{"provider":"minimax","provenance":"reported","source":"agent","messages":[{"role":"user","content":"hi"}]}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, sink.records, "a report carrying unknown fields was stored")
}

func TestUsageRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"no provider", `{"provenance":"reported","source":"agent"}`},
		{"no source", `{"provider":"p","provenance":"reported"}`},
		{"bad provenance", `{"provider":"p","provenance":"guessed","source":"agent"}`},
		{"bad outcome", `{"provider":"p","provenance":"reported","source":"agent","outcome":"TIMEOUT"}`},
		{"bad task class", `{"provider":"p","source":"agent","task_class":"teleportation"}`},
		{"bad route source", `{"provider":"p","source":"agent","route_source":"guess"}`},
		{"bad stream state", `{"provider":"p","source":"agent","stream_state":"half"}`},
		{"raw provider message as error class", `{"provider":"p","source":"agent","error_class":"provider said: sk-secret"}`},
		{"negative attempt", `{"provider":"p","provenance":"reported","source":"agent","attempt":-1}`},
		{"negative tokens", `{"provider":"p","provenance":"reported","source":"agent","input_tokens":-5}`},
		{"negative latency", `{"provider":"p","source":"agent","latency_ms":-1}`},
		{"bad timestamp", `{"provider":"p","provenance":"reported","source":"agent","observed_at":"yesterday"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &memSink{}
			srv := New(nil, Options{Usage: sink, AuthToken: testToken})
			w := post(t, srv, testToken, tc.body)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Empty(t, sink.records, "an invalid report was stored")
		})
	}
}

func TestUsageRejectsOversizedBody(t *testing.T) {
	srv := New(nil, Options{Usage: &memSink{}, AuthToken: testToken})
	big := `{"provider":"p","provenance":"reported","source":"agent","request_id":"` +
		strings.Repeat("x", maxUsageBody) + `"}`
	w := post(t, srv, testToken, big)
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
}

// A busy database is retryable, and the caller must be told that rather than
// being given a generic failure it would not retry.
func TestUsageReportsBusyAsRetryable(t *testing.T) {
	srv := New(nil, Options{Usage: &memSink{err: fmt.Errorf("write: %w", store.ErrBusy)}, AuthToken: testToken})
	w := post(t, srv, testToken, `{"provider":"p","provenance":"reported","source":"agent"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	srv = New(nil, Options{Usage: &memSink{err: errors.New("boom")}, AuthToken: testToken})
	w = post(t, srv, testToken, `{"provider":"p","provenance":"reported","source":"agent"}`)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	// The internal cause must not be echoed to the caller.
	assert.NotContains(t, w.Body.String(), "boom", "response leaks the internal error: %s", w.Body)
}

func TestUsageConflictOnConflictingEventReuse(t *testing.T) {
	srv := New(nil, Options{Usage: &memSink{err: store.ErrUsageConflict}, AuthToken: testToken})
	w := post(t, srv, testToken, `{"provider":"p","provenance":"reported","source":"agent"}`)
	assert.Equal(t, http.StatusConflict, w.Code, "body: %s", w.Body.String())
	var body errorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, errorCodeConflict, body.Error.Code)
	assert.False(t, body.Error.Retryable, "retryable = true, want false for a conflicting reuse")
}

func TestUsageIsUnavailableWithoutASink(t *testing.T) {
	srv := New(nil, Options{AuthToken: testToken})
	w := post(t, srv, testToken, `{"provider":"p","provenance":"reported","source":"agent"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// The canonical event fields survive the wire: the handler maps them onto the
// persisted record without inventing or dropping any of them.
func TestUsageAcceptsCanonicalEventFields(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{
		"request_id": "req-1",
		"attempt": 1,
		"provider": "minimax",
		"model": "MiniMax-M2.7",
		"task_class": "coding",
		"route_source": "controller",
		"input_tokens": 120,
		"input_provenance": "provider_reported",
		"output_tokens": 34,
		"output_provenance": "proxy_reported",
		"source": "litellm.callback",
		"outcome": "PARTIAL_STREAM",
		"error_class": "network",
		"stream_state": "interrupted",
		"ttft_ms": 250,
		"latency_ms": 1900,
		"decision_id": "dec-9"
	}`)
	assert.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)
	require.Len(t, sink.records, 1)
	got := sink.records[0]
	assert.Equal(t, "coding", got.TaskClass)
	assert.Equal(t, store.RouteController, got.RouteSource)
	assert.Equal(t, store.TokenProviderReported, got.InputProvenance)
	assert.Equal(t, store.TokenProxyReported, got.OutputProvenance)
	assert.Equal(t, store.ErrorNetwork, got.ErrorClass)
	assert.Equal(t, store.StreamInterrupted, got.StreamState)
	require.NotNil(t, got.TTFTMS, "ttft_ms = %v, want the measured 250", got.TTFTMS)
	assert.Equal(t, int64(250), *got.TTFTMS)
	require.NotNil(t, got.LatencyMS, "latency_ms = %v, want the measured 1900", got.LatencyMS)
	assert.Equal(t, int64(1900), *got.LatencyMS)
}

// A provenance without a count describes a number nobody observed, so it is
// dropped rather than stored: the row must not claim a count it does not have.
func TestUsageDropsProvenanceWithoutCount(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{"provider":"minimax","provenance":"reported","source":"agent"}`)
	assert.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)
	require.Len(t, sink.records, 1)
	got := sink.records[0]
	assert.Empty(t, got.InputProvenance, "provenance = %q, want none without a count", got.InputProvenance)
	assert.Empty(t, got.OutputProvenance, "provenance = %q, want none without a count", got.OutputProvenance)
	assert.Nil(t, got.InputTokens, "tokens = %v, want unknown", got.InputTokens)
	assert.Nil(t, got.OutputTokens, "tokens = %v, want unknown", got.OutputTokens)
}

// The response is a status, not an echo: a report is not reflected back, so no
// request content ends up in a client's logs by accident.
func TestUsageResponseHasNoContent(t *testing.T) {
	srv := New(nil, Options{Usage: &memSink{}, AuthToken: testToken})
	w := post(t, srv, testToken, `{"provider":"minimax","provenance":"reported","source":"agent","request_id":"req-7"}`)
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "body %q is not JSON", w.Body)
	assert.Len(t, body, 1, "body = %v, want only a status", body)
	assert.Equal(t, "recorded", body["status"], "body = %v, want only a status", body)
}

// Two sources that disagree about one attempt: the second report is a conflict
// the caller is told about (409), and the disagreement itself is kept so it
// stays visible instead of being answered once and lost.
func TestUsageConflictIsReportedAndKept(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "test.db")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	srv := New(nil, Options{Usage: st, AuthToken: testToken})

	first := `{"request_id":"req-1","provider":"minimax","source":"agent","outcome":"SUCCESS",` +
		`"input_tokens":10,"input_provenance":"proxy_reported"}`
	if w := post(t, srv, testToken, first); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	second := `{"request_id":"req-1","provider":"minimax","source":"agent","outcome":"SUCCESS",` +
		`"input_tokens":20,"input_provenance":"proxy_reported"}`
	if w := post(t, srv, testToken, second); w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}

	conflicts, err := st.QueryUsageConflicts(ctx, store.UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].Field != "input_tokens" {
		t.Fatalf("conflicts = %+v, want the disagreeing count", conflicts)
	}
	events, err := st.QueryUsageRecords(ctx, store.UsageQuery{Provider: "minimax"})
	if err != nil {
		t.Fatalf("QueryUsageRecords: %v", err)
	}
	if len(events) != 1 || events[0].InputTokens == nil || *events[0].InputTokens != 10 {
		t.Fatalf("events = %+v, want the first observation kept", events)
	}
}

// countingObserver counts the usage reports the handler hands to the metrics.
type countingObserver struct {
	mu      sync.Mutex
	reports []store.UsageRecord
}

func (c *countingObserver) RouteDecision(string, string, string, string, time.Duration) {}
func (c *countingObserver) RouteSwitch(string, string)                                  {}

func (c *countingObserver) UsageReport(rec store.UsageRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reports = append(c.reports, rec)
}

func (c *countingObserver) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reports)
}

// A repeated report is accepted, but it stored nothing, so it must not be
// counted: the metrics have to agree with what the database holds.
func TestDuplicateUsageReportIsCountedOnce(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "test.db")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err, "store.Open")
	defer st.Close()
	require.NoError(t, st.Migrate(ctx), "Migrate")

	obs := &countingObserver{}
	srv := New(nil, Options{Usage: st, AuthToken: testToken, Metrics: obs})

	report := `{"request_id":"req-1","provider":"minimax","source":"agent","outcome":"SUCCESS",` +
		`"input_tokens":10,"input_provenance":"proxy_reported"}`
	w := post(t, srv, testToken, report)
	require.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)

	w = post(t, srv, testToken, report)
	require.Equal(t, http.StatusAccepted, w.Code, "a repeated report is still a success: %s", w.Body)

	assert.Equal(t, 1, obs.count(), "the repeated report was counted twice")
}
