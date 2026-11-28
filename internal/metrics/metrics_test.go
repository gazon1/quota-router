package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/store"
)

// fakeState is a state reader that returns fixed poll cycles.
type fakeState struct {
	cycles map[string]store.PollCycle
	err    error
}

func (f fakeState) PollCycles(context.Context) (map[string]store.PollCycle, error) {
	return f.cycles, f.err
}

// flakyState is a state reader whose answer can change, so a test can watch
// what a failed collection does to the published state.
type flakyState struct {
	mu     sync.Mutex
	cycles map[string]store.PollCycle
	err    error
}

func (f *flakyState) PollCycles(context.Context) (map[string]store.PollCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cycles, f.err
}

// fail makes every later read fail, the way a locked database does.
func (f *flakyState) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func testConfig() config.Config {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"minimax": {BaseURL: "https://api.minimax.example"}}
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"free-coding": {Model: "commandcode/stealth/glyph-cluster:free"},
	}
	return cfg
}

// exhaustedCycle is a provider whose quota window is empty.
func exhaustedCycle(now time.Time) store.PollCycle {
	limit := 100.0
	remaining := 0.0
	return store.PollCycle{
		Provider: "minimax",
		Snapshot: store.QuotaSnapshot{
			Provider:   "minimax",
			State:      store.QuotaAvailable,
			Source:     "minimax_subscription",
			ObservedAt: now,
			Windows:    []store.QuotaWindow{{Window: "5h", Limit: &limit, Remaining: &remaining}},
		},
		Health:    store.HealthRecord{Provider: "minimax", State: store.Healthy, ObservedAt: now},
		AttemptAt: now,
	}
}

// unknownCycle is a provider whose quota could not be established.
func unknownCycle(now time.Time) store.PollCycle {
	reason := store.ReasonFetchFailed
	return store.PollCycle{
		Provider: "commandcode",
		Snapshot: store.QuotaSnapshot{
			Provider:      "commandcode",
			State:         store.QuotaUnknown,
			UnknownReason: &reason,
			Source:        "commandcode_subscription",
			ObservedAt:    now,
		},
		Health:    store.HealthRecord{Provider: "commandcode", State: store.Healthy, ObservedAt: now},
		AttemptAt: now,
	}
}

// observedCycle is a provider whose quota and health were observed at the
// given moment, with a fresh poll attempt behind it.
func observedCycle(now, observedAt time.Time) store.PollCycle {
	limit := 100.0
	remaining := 50.0
	return store.PollCycle{
		Provider: "minimax",
		Snapshot: store.QuotaSnapshot{
			Provider:   "minimax",
			State:      store.QuotaAvailable,
			Source:     "minimax_subscription",
			ObservedAt: observedAt,
			Windows:    []store.QuotaWindow{{Window: "5h", Limit: &limit, Remaining: &remaining}},
		},
		Health:    store.HealthRecord{Provider: "minimax", State: store.Healthy, ObservedAt: observedAt},
		AttemptAt: now,
	}
}

// scrape renders the exposition of one metrics instance.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func TestExpositionPublishesRegisteredMetrics(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{"minimax": exhaustedCycle(now)}})
	m.PollAttempt("minimax", 1, true, "", "", 10*time.Millisecond)
	m.PollAttempt("minimax", 2, false, "fetch_failed", "", 10*time.Millisecond)
	m.RouteDecision("selected", "minimax", "free-coding", "coding", 5*time.Millisecond)
	m.RouteSwitch("commandcode", "minimax")
	m.UsageReport(store.UsageRecord{Provider: "minimax", Outcome: store.OutcomeSuccess})

	body := scrape(t, m)
	for _, name := range []string{
		"quota_router_provider_quota_state",
		"quota_router_provider_quota_remaining",
		"quota_router_provider_health_state",
		"quota_router_poll_attempts_total",
		"quota_router_poll_errors_total",
		"quota_router_route_decisions_total",
		"quota_router_route_switches_total",
		"quota_router_local_usage_reports_total",
		"quota_router_db_migrations_applied_at_startup",
	} {
		assert.Contains(t, body, name)
	}
}

// The exposition is served on GET /metrics only. Every other path and method
// is refused, so the endpoint answers scrapes and nothing else.
func TestExpositionIsServedOnGetMetricsOnly(t *testing.T) {
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{"minimax": exhaustedCycle(time.Now().UTC())}})

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "quota_router_")

	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code, "another path must not carry the exposition")

	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "another method must not carry the exposition")
}

// An unknown quota and an exhausted quota are different facts: the unknown one
// has no number at all, the exhausted one has a zero.
func TestUnknownQuotaIsNotZeroRemaining(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax":     exhaustedCycle(now),
		"commandcode": unknownCycle(now),
	}})
	body := scrape(t, m)

	assert.Contains(t, body, `quota_router_provider_quota_state{provider="commandcode",source="commandcode_subscription",state="UNKNOWN"} 1`)
	assert.Contains(t, body, `quota_router_provider_quota_unknown_reason{provider="commandcode",reason="fetch_failed"} 1`)
	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="EXHAUSTED"} 1`)
	assert.Contains(t, body, `quota_router_provider_quota_remaining{provider="minimax",window="5h"} 0`)
	// The unknown provider carries no quota number at all.
	assert.NotContains(t, body, `quota_router_provider_quota_remaining{provider="commandcode"`)
}

// Local usage is what this installation counted of its own requests. It must
// never look like provider subscription quota.
func TestLocalUsageIsSeparateFromProviderQuota(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{"minimax": exhaustedCycle(now)}})
	tokens := 1200
	m.UsageReport(store.UsageRecord{
		Provider:     "minimax",
		Outcome:      store.OutcomeSuccess,
		InputTokens:  &tokens,
		OutputTokens: &tokens,
	})
	body := scrape(t, m)

	assert.Contains(t, body, "quota_router_local_usage_tokens_total")
	assert.Contains(t, body, `quota_router_local_usage_tokens_total{kind="input",provider="minimax"} 1200`)
	// The quota of the same provider is untouched by the local count.
	assert.Contains(t, body, `quota_router_provider_quota_remaining{provider="minimax",window="5h"} 0`)
	assert.NotContains(t, body, "quota_router_provider_quota_tokens_total")
}

// A label outside the bounded vocabulary is reduced, so a scrape cannot grow a
// new series per session, request or credential.
func TestLabelVocabularyIsBounded(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{"minimax": exhaustedCycle(now)}})
	m.UsageReport(store.UsageRecord{Provider: "sk-live-secret-token", Outcome: store.OutcomeSuccess})
	m.RouteDecision("selected", "minimax", "session-42f0a1", "coding", time.Millisecond)
	m.PollAttempt("minimax", 1, false, "malformed", "PROVIDER_ERROR", time.Millisecond)
	body := scrape(t, m)

	assert.NotContains(t, body, "sk-live-secret-token")
	assert.NotContains(t, body, "session-42f0a1")
	assert.Contains(t, body, `provider="other"`)
	assert.Contains(t, body, `quota_router_poll_errors_total{error_class="provider_error",provider="minimax"} 1`)
}

// The task class, the outcome and the error class are closed vocabularies.
func TestClosedVocabularies(t *testing.T) {
	m := New(testConfig(), nil)
	m.RouteDecision("selected", "minimax", "free-coding", "not-a-task-class", time.Millisecond)
	m.UsageReport(store.UsageRecord{Provider: "minimax", Outcome: "WEIRD", ErrorClass: "weird"})
	body := scrape(t, m)

	assert.Contains(t, body, `task_class="other"`)
	assert.Contains(t, body, `outcome="other"`)
	assert.Contains(t, body, `error_class="other"`)
}

// A scrape reads one consistent state. Prometheus may scrape concurrently, so
// two scrapes must not interleave one refresh with the other's read of the
// gauges: every scrape sees the exhausted provider and the unknown one.
func TestConcurrentScrapesSeeOneConsistentState(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax":     exhaustedCycle(now),
		"commandcode": unknownCycle(now),
	}})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				rec := httptest.NewRecorder()
				m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				body := rec.Body.String()
				assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="EXHAUSTED"} 1`)
				assert.Contains(t, body, `quota_router_provider_quota_state{provider="commandcode",source="commandcode_subscription",state="UNKNOWN"} 1`)
				assert.Contains(t, body, `quota_router_provider_quota_remaining{provider="minimax",window="5h"} 0`)
				assert.NotContains(t, body, `quota_router_provider_quota_remaining{provider="commandcode"`)
			}
		}()
	}
	wg.Wait()
}

// An observation dated in the future cannot be believed, so it has no age: a
// negative age would be invalid operational information. The state stays
// UNKNOWN, and the age series is left out rather than published as a number
// nobody can interpret.
func TestFutureDatedObservationHasNoNegativeAge(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour)
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax": observedCycle(now, future),
	}})

	body := scrape(t, m)

	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="UNKNOWN"} 1`)
	assert.Contains(t, body, `quota_router_provider_health_state{provider="minimax",state="UNKNOWN"} 1`)
	assert.NotContains(t, body, "quota_router_provider_quota_snapshot_age_seconds",
		"a future-dated observation published a quota age")
	assert.NotContains(t, body, "quota_router_provider_health_age_seconds",
		"a future-dated observation published a health age")
}

// A stale observation is still an observation: it keeps its real age, so a
// monitoring system can tell a slightly stale provider from one that stopped
// answering hours ago. An UNKNOWN quota still publishes no quota number.
func TestStaleObservationKeepsItsAge(t *testing.T) {
	now := time.Now().UTC()
	observed := now.Add(-10 * time.Minute)
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax": observedCycle(now, observed),
	}})

	body := scrape(t, m)

	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="UNKNOWN"} 1`)
	assert.Contains(t, body, `quota_router_provider_quota_unknown_reason{provider="minimax",reason="stale"} 1`)
	assert.Contains(t, body, `quota_router_provider_health_state{provider="minimax",state="UNKNOWN"} 1`)
	assert.InDelta(t, 600, gaugeValue(t, body, "quota_router_provider_quota_snapshot_age_seconds", `provider="minimax"`), 5,
		"the stale observation lost its age")
	assert.InDelta(t, 600, gaugeValue(t, body, "quota_router_provider_health_age_seconds", `provider="minimax"`), 5,
		"the stale observation lost its health age")
	assert.NotContains(t, body, `quota_router_provider_quota_remaining{provider="minimax"`,
		"an unknown quota published a remaining number")
	assert.NotContains(t, body, `quota_router_provider_quota_limit{provider="minimax"`,
		"an unknown quota published a limit")
}

// A provider nobody has observed yet has no age at all: the series is absent
// rather than zero, and the quota is UNKNOWN without a number.
func TestNeverObservedProviderHasNoAge(t *testing.T) {
	reason := store.ReasonNotObserved
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax": {
			Provider: "minimax",
			Snapshot: store.QuotaSnapshot{
				Provider:      "minimax",
				State:         store.QuotaUnknown,
				UnknownReason: &reason,
				Source:        "minimax_subscription",
			},
			Health: store.HealthRecord{Provider: "minimax", State: store.Unknown},
		},
	}})

	body := scrape(t, m)

	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="UNKNOWN"} 1`)
	assert.Contains(t, body, `quota_router_provider_quota_unknown_reason{provider="minimax",reason="not_observed"} 1`)
	assert.Contains(t, body, `quota_router_provider_health_state{provider="minimax",state="UNKNOWN"} 1`)
	assert.NotContains(t, body, "quota_router_provider_quota_snapshot_age_seconds",
		"a provider that was never observed published a quota age")
	assert.NotContains(t, body, "quota_router_provider_health_age_seconds",
		"a provider that was never observed published a health age")
	assert.NotContains(t, body, `quota_router_provider_quota_remaining{provider="minimax"`,
		"an unknown quota published a remaining number")
	assert.NotContains(t, body, `quota_router_provider_quota_limit{provider="minimax"`,
		"an unknown quota published a limit")
}

// The counters and the state gauges are written by different goroutines and
// read by the scrape, so the two must not corrupt each other.
func TestConcurrentEventsAndScrapesAreSafe(t *testing.T) {
	now := time.Now().UTC()
	m := New(testConfig(), fakeState{cycles: map[string]store.PollCycle{
		"minimax": observedCycle(now, now),
	}})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				m.PollAttempt("minimax", 1, true, "", "", time.Millisecond)
				m.RouteDecision("selected", "minimax", "free-coding", "coding", time.Millisecond)
				m.UsageReport(store.UsageRecord{Provider: "minimax", Outcome: store.OutcomeSuccess})
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				rec := httptest.NewRecorder()
				m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				assert.Equal(t, http.StatusOK, rec.Code)
			}
		}()
	}
	wg.Wait()

	body := scrape(t, m)
	assert.Contains(t, body, "quota_router_poll_attempts_total")
	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="AVAILABLE"} 1`)
}

// gaugeValue reads one gauge value out of an exposition. An age moves while
// the test runs, so a test compares it with a tolerance.
func gaugeValue(t *testing.T, body, name, labels string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, name+"{") || !strings.Contains(line, labels) {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2, "line %q", line)
		value, err := strconv.ParseFloat(fields[1], 64)
		require.NoError(t, err, "value of %q", line)
		return value
	}
	require.Fail(t, "no series %s{%s} in the exposition", name, labels)
	return 0
}

// A failed read must not look like "no provider was ever observed": the last
// published state stays, and the failure is counted.
func TestFailedStateCollectionKeepsTheLastObservation(t *testing.T) {
	now := time.Now().UTC()
	state := &flakyState{cycles: map[string]store.PollCycle{"minimax": exhaustedCycle(now)}}
	m := New(testConfig(), state)

	body := scrape(t, m)
	require.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="EXHAUSTED"} 1`)

	state.fail(errors.New("database is locked"))
	body = scrape(t, m)

	assert.Contains(t, body, `quota_router_provider_quota_state{provider="minimax",source="minimax_subscription",state="EXHAUSTED"} 1`,
		"the failed collection dropped the last observation")
	assert.Contains(t, body, "quota_router_state_collection_errors_total 1")
}
