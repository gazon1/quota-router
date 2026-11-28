package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	} {
		assert.Contains(t, body, name)
	}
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
