package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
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
		"source": "bifrost.quota_decision",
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

// A successful non-streaming provider attempt may carry no usage. It is still
// one attempt and its unknown counts stay nil, never zero.
func TestUsageAcceptsSuccessfulAttemptWithoutCounts(t *testing.T) {
	sink := &memSink{}
	srv := New(nil, Options{Usage: sink, AuthToken: testToken})

	w := post(t, srv, testToken, `{
		"request_id": "req-no-usage",
		"attempt": 1,
		"provider": "commandcode-account-a",
		"model": "meta/muse-ember-1.1:free",
		"source": "bifrost.quota_decision",
		"outcome": "SUCCESS",
		"stream_state": "not_streamed",
		"decision_id": "dec-no-usage"
	}`)
	assert.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body)
	require.Len(t, sink.records, 1)
	got := sink.records[0]
	assert.Equal(t, store.OutcomeSuccess, got.Outcome)
	assert.Nil(t, got.InputTokens, "input_tokens = %v, want unknown", got.InputTokens)
	assert.Nil(t, got.OutputTokens, "output_tokens = %v, want unknown", got.OutputTokens)
	assert.Empty(t, got.InputProvenance)
	assert.Empty(t, got.OutputProvenance)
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
		"source": "bifrost.quota_decision",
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

type usageHistoryResponse struct {
	Usage      []usageItem `json:"usage"`
	Limit      int         `json:"limit"`
	NextCursor string      `json:"next_cursor"`
}

func newUsageHistoryServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "usage-history.db")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err, "store.Open")
	t.Cleanup(func() { st.Close() })
	require.NoError(t, st.Migrate(context.Background()), "Migrate")
	return New(nil, Options{Usage: st, AuthToken: testToken}), st
}

func getUsage(t *testing.T, srv *Server, token, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func decodeUsageHistory(t *testing.T, w *httptest.ResponseRecorder) usageHistoryResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var body usageHistoryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "body: %s", w.Body.String())
	return body
}

func usageRequestIDs(items []usageItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.RequestID)
	}
	return out
}

func TestUsageHistoryRequiresToken(t *testing.T) {
	srv, _ := newUsageHistoryServer(t)
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"no token", ""},
		{"wrong token", "wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := getUsage(t, srv, tc.token, "/v1/usage")
			assert.Equal(t, http.StatusUnauthorized, w.Code)
		})
	}

	noTokenServer := New(nil, Options{})
	w := getUsage(t, noTokenServer, testToken, "/v1/usage")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "an unconfigured token must refuse history too")
}

func TestUsageHistoryEmptyAndUnavailable(t *testing.T) {
	srv, _ := newUsageHistoryServer(t)
	body := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage"))
	assert.Empty(t, body.Usage)
	assert.Equal(t, store.DefaultUsageQueryLimit, body.Limit)
	assert.Empty(t, body.NextCursor)

	unavailable := New(nil, Options{AuthToken: testToken})
	w := getUsage(t, unavailable, testToken, "/v1/usage")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestUsageHistoryFilters(t *testing.T) {
	srv, st := newUsageHistoryServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	records := []store.UsageRecord{
		{RequestID: "r-1", Attempt: 1, Provider: "minimax", Model: "mm-fast", TaskClass: "coding",
			Source: "agent", Outcome: store.OutcomeSuccess, DecisionID: "dec-1", ObservedAt: base},
		{RequestID: "r-2", Attempt: 1, Provider: "commandcode", Model: "cc-fast", TaskClass: "routine",
			Source: "bifrost.quota_decision", Outcome: store.OutcomePartialStream, ErrorClass: store.ErrorNetwork,
			DecisionID: "dec-2", ObservedAt: base.Add(time.Minute)},
		{RequestID: "r-3", Attempt: 1, Provider: "minimax", Model: "mm-slow", TaskClass: "coding",
			Source: "agent", Outcome: store.OutcomeUnknown, ObservedAt: base.Add(2 * time.Minute)},
	}
	for _, rec := range records {
		require.NoError(t, st.SaveUsageRecord(ctx, rec), "SaveUsageRecord %s", rec.RequestID)
	}

	cases := []struct {
		name string
		path string
		want []string
	}{
		{"provider", "/v1/usage?provider=minimax", []string{"r-3", "r-1"}},
		{"model", "/v1/usage?model=mm-fast", []string{"r-1"}},
		{"alias", "/v1/usage?alias=cc-fast", []string{"r-2"}},
		{"task class", "/v1/usage?task_class=coding", []string{"r-3", "r-1"}},
		{"outcome", "/v1/usage?outcome=PARTIAL_STREAM", []string{"r-2"}},
		{"error class", "/v1/usage?error_class=network", []string{"r-2"}},
		{"decision id", "/v1/usage?decision_id=dec-1", []string{"r-1"}},
		{"decision ids", "/v1/usage?decision_ids=dec-1%2Cdec-2", []string{"r-2", "r-1"}},
		{"request id", "/v1/usage?request_id=r-1", []string{"r-1"}},
		{"request ids", "/v1/usage?request_ids=r-2%2Cr-3", []string{"r-3", "r-2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := decodeUsageHistory(t, getUsage(t, srv, testToken, tc.path))
			assert.Equal(t, tc.want, usageRequestIDs(body.Usage))
		})
	}

	since := base.Add(time.Minute).Format(time.RFC3339)
	until := base.Add(2 * time.Minute).Format(time.RFC3339)
	body := decodeUsageHistory(t, getUsage(t, srv, testToken,
		"/v1/usage?since="+url.QueryEscape(since)+"&until="+url.QueryEscape(until)))
	assert.Equal(t, []string{"r-3", "r-2"}, usageRequestIDs(body.Usage), "inclusive time window")
}

func TestUsageHistoryPaginationWithEqualTimestamps(t *testing.T) {
	srv, st := newUsageHistoryServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC)
	records := []store.UsageRecord{
		{RequestID: "same-1", Attempt: 1, Provider: "p", Source: "agent", Outcome: store.OutcomeSuccess, ObservedAt: base},
		{RequestID: "same-2", Attempt: 1, Provider: "p", Source: "agent", Outcome: store.OutcomeSuccess, ObservedAt: base},
		{RequestID: "same-3", Attempt: 1, Provider: "p", Source: "agent", Outcome: store.OutcomeSuccess, ObservedAt: base},
		{RequestID: "fraction-1", Attempt: 1, Provider: "p", Source: "agent", Outcome: store.OutcomeSuccess, ObservedAt: base.Add(123 * time.Millisecond)},
		{RequestID: "fraction-2", Attempt: 1, Provider: "p", Source: "agent", Outcome: store.OutcomeSuccess, ObservedAt: base.Add(123*time.Millisecond + 456*time.Nanosecond)},
	}
	for _, rec := range records {
		require.NoError(t, st.SaveUsageRecord(ctx, rec), "SaveUsageRecord %s", rec.RequestID)
	}

	var (
		seen     []string
		cursor   string
		first    = true
		want     = []string{"fraction-2", "fraction-1", "same-3", "same-2", "same-1"}
		inserted = false
	)
	for {
		path := "/v1/usage?limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		body := decodeUsageHistory(t, getUsage(t, srv, testToken, path))
		seen = append(seen, usageRequestIDs(body.Usage)...)
		if first {
			// A row inserted after page one must not shift or duplicate the
			// already-read page; the cursor establishes the page boundary.
			require.NoError(t, st.SaveUsageRecord(ctx, store.UsageRecord{
				RequestID: "inserted-later", Attempt: 1, Provider: "p", Source: "agent",
				Outcome: store.OutcomeSuccess, ObservedAt: base.Add(time.Hour),
			}), "insert between pages")
			inserted = true
			first = false
		}
		if body.NextCursor == "" {
			break
		}
		cursor = body.NextCursor
	}
	assert.True(t, inserted)
	assert.Equal(t, want, seen, "each keyset page must be disjoint and complete")

	// The newest row omitted from the first cursor walk is visible in a fresh
	// first page, proving the key belongs to pagination rather than the filter.
	body := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage?limit=1"))
	assert.Equal(t, []string{"inserted-later"}, usageRequestIDs(body.Usage))
}

func TestUsageHistoryRejectsAmbiguousAndInvalidQuery(t *testing.T) {
	srv, _ := newUsageHistoryServer(t)
	paths := []string{
		"/v1/usage?offset=1",
		"/v1/usage?unknown=value",
		"/v1/usage?limit=1&limit=2",
		"/v1/usage?limit=not-a-number",
		"/v1/usage?limit=-1",
		"/v1/usage?since=not-a-time",
		"/v1/usage?since=2026-12-10T12%3A00%3A00Z&until=2026-12-10T11%3A00%3A00Z",
		"/v1/usage?outcome=BOGUS",
		"/v1/usage?task_class=teleportation",
		"/v1/usage?error_class=weird",
		"/v1/usage?model=mm&alias=mm",
		"/v1/usage?decision_id=dec-1&decision_ids=dec-2",
		"/v1/usage?request_id=req-1&request_ids=req-2",
		"/v1/usage?cursor=not-base64",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			w := getUsage(t, srv, testToken, path)
			assert.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
			var body errorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, errorCodeInvalidRequest, body.Error.Code)
		})
	}

	body := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage?limit=5000"))
	assert.Equal(t, store.MaxUsageQueryLimit, body.Limit)
}

type pageUsageReader struct {
	page store.UsagePage
	err  error
}

func (r pageUsageReader) QueryUsagePage(context.Context, store.UsageQuery) (store.UsagePage, error) {
	return r.page, r.err
}

type failingUsageReader struct {
	err error
}

func (f failingUsageReader) QueryUsagePage(context.Context, store.UsageQuery) (store.UsagePage, error) {
	return store.UsagePage{}, f.err
}

func TestUsageHistoryReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"busy", fmt.Errorf("read: %w", store.ErrBusy), http.StatusServiceUnavailable},
		{"internal", errors.New("boom"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(nil, Options{UsageReader: failingUsageReader{err: tc.err}, AuthToken: testToken})
			w := getUsage(t, srv, testToken, "/v1/usage")
			assert.Equal(t, tc.want, w.Code)
			assert.NotContains(t, w.Body.String(), "boom", "internal error leaked: %s", w.Body.String())
		})
	}
}

func TestUsageHistoryResponseHidesInternalIDAndMissingValues(t *testing.T) {
	srv, st := newUsageHistoryServer(t)
	require.NoError(t, st.SaveUsageRecord(context.Background(), store.UsageRecord{
		RequestID: "req-null", Attempt: 1, Provider: "minimax", Source: "bifrost.quota_decision",
		Outcome: store.OutcomeUnknown, ObservedAt: time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC),
	}), "SaveUsageRecord")

	w := getUsage(t, srv, testToken, "/v1/usage")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var envelope struct {
		Usage []map[string]json.RawMessage `json:"usage"`
		Limit int                          `json:"limit"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope), "body: %s", w.Body.String())
	require.Len(t, envelope.Usage, 1)
	item := envelope.Usage[0]
	assert.NotContains(t, item, "id", "the internal row id must not be exposed")
	for _, key := range []string{"input_tokens", "input_provenance", "output_tokens", "output_provenance", "decision_id", "error_class"} {
		assert.NotContains(t, item, key, "missing %s must stay absent", key)
	}
	var outcome string
	require.NoError(t, json.Unmarshal(item["outcome"], &outcome))
	assert.Equal(t, string(store.OutcomeUnknown), outcome)
}

func TestUsageHistorySerializesZeroAttempt(t *testing.T) {
	srv := New(nil, Options{
		AuthToken: testToken,
		UsageReader: pageUsageReader{page: store.UsagePage{Records: []store.UsageRecord{{
			RequestID: "zero-attempt", Provider: "minimax", Source: "agent",
			Outcome:    store.OutcomeSuccess,
			ObservedAt: time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC),
			ReceivedAt: time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC),
		}}}},
	})

	w := getUsage(t, srv, testToken, "/v1/usage")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var envelope struct {
		Usage []map[string]json.RawMessage `json:"usage"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope), "body: %s", w.Body.String())
	require.Len(t, envelope.Usage, 1)
	raw, ok := envelope.Usage[0]["attempt"]
	require.True(t, ok, "attempt is absent from the response: %s", w.Body.String())
	var attempt int
	require.NoError(t, json.Unmarshal(raw, &attempt))
	assert.Equal(t, 0, attempt, "zero means the first attempt and must survive JSON")
}

func TestUsageHistoryMaxPageReturnsCursorWithLookahead(t *testing.T) {
	srv, st := newUsageHistoryServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	for i := 0; i < store.MaxUsageQueryLimit+1; i++ {
		require.NoError(t, st.SaveUsageRecord(ctx, store.UsageRecord{
			RequestID: "max-page-" + strconv.Itoa(i), Attempt: 1, Provider: "p", Source: "agent",
			Outcome: store.OutcomeSuccess, ObservedAt: base,
		}), "SaveUsageRecord %d", i)
	}

	first := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage?limit=1000"))
	require.Len(t, first.Usage, store.MaxUsageQueryLimit)
	assert.Equal(t, store.MaxUsageQueryLimit, first.Limit)
	require.NotEmpty(t, first.NextCursor, "the lookahead row must produce another-page cursor")

	second := decodeUsageHistory(t, getUsage(t, srv, testToken,
		"/v1/usage?limit=1000&cursor="+url.QueryEscape(first.NextCursor)))
	assert.Len(t, second.Usage, 1)
	assert.Empty(t, second.NextCursor)

	seen := make(map[string]bool, store.MaxUsageQueryLimit+1)
	for _, item := range append(first.Usage, second.Usage...) {
		require.False(t, seen[item.RequestID], "request %q appeared twice across pages", item.RequestID)
		seen[item.RequestID] = true
	}
	assert.Len(t, seen, store.MaxUsageQueryLimit+1, "the two pages must cover every row once")
	for i := 0; i < store.MaxUsageQueryLimit+1; i++ {
		require.True(t, seen["max-page-"+strconv.Itoa(i)], "request max-page-%d was skipped", i)
	}
}

func TestUsageHistoryPreservesProvenanceForBothSources(t *testing.T) {
	srv, _ := newUsageHistoryServer(t)
	cases := []struct {
		name                                   string
		body                                   string
		requestID                              string
		source, outcome, inputProv, outputProv string
		streamState                            string
		inputTokens, outputTokens              int
		ttftMS, latencyMS                      int64
	}{
		{
			name:      "agent",
			requestID: "agent-prov",
			body: `{"request_id":"agent-prov","attempt":1,"provider":"minimax","source":"agent",` +
				`"outcome":"SUCCESS","stream_state":"complete","ttft_ms":120,"latency_ms":450,` +
				`"input_tokens":10,"input_provenance":"provider_reported",` +
				`"output_tokens":20,"output_provenance":"agent_reported"}`,
			source: "agent", outcome: "SUCCESS", streamState: "complete",
			inputProv: "provider_reported", outputProv: "agent_reported",
			inputTokens: 10, outputTokens: 20, ttftMS: 120, latencyMS: 450,
		},
		{
			name:      "callback",
			requestID: "callback-prov",
			body: `{"request_id":"callback-prov","attempt":1,"provider":"minimax",` +
				`"source":"bifrost.quota_decision","outcome":"PARTIAL_STREAM",` +
				`"stream_state":"interrupted","ttft_ms":250,"latency_ms":1900,"input_tokens":11,` +
				`"input_provenance":"proxy_reported","output_tokens":12,"output_provenance":"provider_reported"}`,
			source: "bifrost.quota_decision", outcome: "PARTIAL_STREAM", streamState: "interrupted",
			inputProv: "proxy_reported", outputProv: "provider_reported",
			inputTokens: 11, outputTokens: 12, ttftMS: 250, latencyMS: 1900,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for delivery := 1; delivery <= 2; delivery++ {
				w := post(t, srv, testToken, tc.body)
				require.Equal(t, http.StatusAccepted, w.Code, "delivery %d: %s", delivery, w.Body.String())
			}
			body := decodeUsageHistory(t, getUsage(t, srv, testToken,
				"/v1/usage?request_id="+url.QueryEscape(tc.requestID)))
			require.Len(t, body.Usage, 1, "duplicate delivery created a second read row")
			item := body.Usage[0]
			assert.Equal(t, tc.source, item.Source)
			assert.Equal(t, tc.outcome, item.Outcome)
			assert.Equal(t, tc.streamState, item.StreamState)
			assert.Equal(t, tc.inputProv, item.InputProvenance)
			assert.Equal(t, tc.outputProv, item.OutputProvenance)
			require.NotNil(t, item.InputTokens)
			assert.Equal(t, tc.inputTokens, *item.InputTokens)
			require.NotNil(t, item.OutputTokens)
			assert.Equal(t, tc.outputTokens, *item.OutputTokens)
			require.NotNil(t, item.TTFTMS)
			assert.Equal(t, tc.ttftMS, *item.TTFTMS)
			require.NotNil(t, item.LatencyMS)
			assert.Equal(t, tc.latencyMS, *item.LatencyMS)
		})
	}
}

func TestUsageHistoryPublishesAdmissionAttemptID(t *testing.T) {
	srv, st := newUsageHistoryServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	records := []store.UsageRecord{
		{RequestID: "with-attempt", Attempt: 1, Provider: "commandcode", Source: "bifrost",
			Outcome: store.OutcomeSuccess, AdmissionAttemptID: "attempt-123", ObservedAt: base},
		{RequestID: "without-attempt", Attempt: 1, Provider: "commandcode", Source: "bifrost",
			Outcome: store.OutcomeSuccess, ObservedAt: base.Add(time.Minute)},
	}
	for _, rec := range records {
		require.NoError(t, st.SaveUsageRecord(ctx, rec), "SaveUsageRecord %s", rec.RequestID)
	}

	body := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage"))
	if len(body.Usage) != 2 {
		t.Fatalf("usage len=%d", len(body.Usage))
	}
	byRequest := map[string]usageItem{}
	for _, item := range body.Usage {
		byRequest[item.RequestID] = item
	}
	if got := byRequest["with-attempt"].AttemptID; got != "attempt-123" {
		t.Fatalf("attempt_id=%q", got)
	}
	if got := byRequest["without-attempt"].AttemptID; got != "" {
		t.Fatalf("old record attempt_id=%q, want empty", got)
	}

	raw := getUsage(t, srv, testToken, "/v1/usage").Body.String()
	if !bytes.Contains([]byte(raw), []byte(`"attempt_id":"attempt-123"`)) {
		t.Fatalf("raw response missing attempt_id: %s", raw)
	}
}
