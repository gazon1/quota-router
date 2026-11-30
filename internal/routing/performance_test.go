package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// perfCatalogue is a catalogue where the configured order does not
// distinguish the two candidates the performance preference compares: the
// same provider, the same provider priority and the same model priority. Only
// there may the preference act.
func perfCatalogue() settings.Catalogue {
	cfg := testConfig()
	cfg.Routing.Providers["commandcode"] = settings.ProviderRouting{
		Priority: 1,
		Models:   map[string]int{"cc-coding": 1, "cc-fast": 1},
	}
	return cfg
}

// perfState is the state the performance tests select with: both candidates
// are viable and both have a usable summary.
func perfState() SelectState {
	return SelectState{
		Now:         selNow,
		Quota:       availableQuota(selNow, "commandcode", "minimax"),
		Health:      healthyProviders(selNow, "commandcode", "minimax"),
		QuotaMaxAge: time.Hour,
		Performance: map[string]PerformanceRecord{
			PerformanceKey("cc-coding", ""): perfRecord("cc-coding", 100),
			PerformanceKey("cc-fast", ""):   perfRecord("cc-fast", 10),
		},
	}
}

func perfSelector(policy settings.Performance) Selector {
	return Selector{Mode: settings.RoutingModeActive, Catalogue: settings.Catalogue{
		ModelAliases: perfCatalogue().ModelAliases,
		Routing:      perfCatalogue().Routing,
		Performance:  policy,
	}}
}

func at(t time.Time) *time.Time { return &t }

// TestPerformanceNeedsTheSustainedWindow proves that evidence from a burst
// may not displace a route: the observations behind a summary have to be
// spread over the configured sustained window.
func TestPerformanceNeedsTheSustainedWindow(t *testing.T) {
	policy := perfPolicy()
	policy.SustainedWindow = 15 * time.Minute
	sel := perfSelector(policy)
	state := perfState()

	// The evidence is a burst: it does not span the sustained window.
	burst := perfRecord("cc-fast", 10)
	burst.Span = time.Minute
	state.Performance[PerformanceKey("cc-fast", "")] = burst
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "a burst of evidence displaced the route")
	assert.False(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.Equal(t, "sustained_window", d.Performance.Blocked)

	// The same evidence, spread over the sustained window.
	sustained := perfRecord("cc-fast", 10)
	sustained.Span = 20 * time.Minute
	state.Performance[PerformanceKey("cc-fast", "")] = sustained
	d = sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-fast", d.SelectedAlias, "the switch did not happen on sustained evidence")
	assert.True(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Equal(t, "cc-fast", d.Performance.Hysteresis.Route)
}

func TestPerformanceCooldownBlocksAnotherSwitch(t *testing.T) {
	policy := perfPolicy()
	policy.Cooldown = 30 * time.Minute
	sel := perfSelector(policy)
	state := perfState()
	state.PerformanceHysteresis = PerformanceHysteresis{
		Route:         "cc-coding",
		CooldownUntil: at(selNow.Add(10 * time.Minute)),
	}
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "the cooldown did not block the switch")
	assert.False(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.Equal(t, "cooldown", d.Performance.Blocked)
}

func TestPerformanceExactTieKeepsTheConfiguredOrder(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	state.Performance[PerformanceKey("cc-fast", "")] = perfRecord("cc-fast", 100)
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "a tie did not keep the configured order")
	assert.False(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.Contains(t, d.Performance.Reason, "no candidate is measurably better")
}

func TestPerformanceDisabledHasNoEffect(t *testing.T) {
	policy := perfPolicy()
	policy.Enabled = false
	sel := perfSelector(policy)
	d := sel.Select(baseRequest(), perfState())
	assert.Equal(t, "cc-coding", d.SelectedAlias)
	assert.False(t, d.PerformanceInfluenced)
	assert.Nil(t, d.Performance, "a disabled preference must not explain itself")
}

func TestPerformanceNeverRetainsAHardIneligibleRoute(t *testing.T) {
	cfg := perfCatalogue()
	// Two providers at the same priority: the performance route may be one of
	// them, so the hysteresis really has something to retain.
	cfg.Routing.Providers["minimax"] = settings.ProviderRouting{Priority: 1, Models: map[string]int{"mm-general": 1}}
	sel := Selector{Mode: settings.RoutingModeActive, Catalogue: settings.Catalogue{ModelAliases: cfg.ModelAliases, Routing: cfg.Routing, Performance: perfPolicy()}}
	state := perfState()
	state.Performance[PerformanceKey("mm-general", "")] = perfRecord("mm-general", 5)
	state.PerformanceHysteresis = PerformanceHysteresis{Route: "mm-general"}
	// The route performance prefers is not viable any more.
	health := healthyProviders(selNow, "commandcode", "minimax")
	health["minimax"] = quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonServerError, selNow)
	state.Health = health

	d := sel.Select(baseRequest(), state)
	assert.NotEqual(t, "mm-general", d.SelectedAlias, "a hard-ineligible route was retained by the hysteresis")
	require.NotNil(t, d.Performance)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.NotEqual(t, "mm-general", d.Performance.Hysteresis.Route, "the ineligible performance route was kept")
}

// TestPerformanceNeverOverridesAViableAffinity proves that the session
// affinity wins: the preference is not even consulted.
func TestPerformanceNeverOverridesAViableAffinity(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	state.Affinity = &Affinity{SessionID: "s1", Alias: "cc-coding", ExpiresAt: selNow.Add(time.Hour)}
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "performance displaced a viable affinity")
	assert.True(t, d.AffinityInfluenced)
	assert.False(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.False(t, d.Performance.Considered, "the preference was consulted although the affinity decided")
	assert.Contains(t, d.Performance.Reason, "affinity")
}

// TestPerformanceKeepsItsPreferredRoute proves that the route performance
// prefers survives a decision in which no candidate beats it.
func TestPerformanceKeepsItsPreferredRoute(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	state.PerformanceHysteresis = PerformanceHysteresis{Route: "cc-fast"}
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-fast", d.SelectedAlias, "the preferred route was not kept")
	assert.True(t, d.PerformanceInfluenced, "the preferred route did not influence the decision")
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Equal(t, "cc-fast", d.Performance.Hysteresis.Route)
}

func TestPerformanceComparesTheSameTaskClass(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	state.Performance = map[string]PerformanceRecord{
		PerformanceKey("cc-coding", "coding"): perfRecordClass("cc-coding", "coding", 100),
		PerformanceKey("cc-fast", "coding"):   perfRecordClass("cc-fast", "coding", 10),
	}
	req := baseRequest()
	req.TaskClass = TaskCoding
	d := sel.Select(req, state)
	assert.Equal(t, "cc-fast", d.SelectedAlias, "the task class breakdown did not break the tie")

	// A summary of another task class is not evidence about this one.
	state.Performance = map[string]PerformanceRecord{
		PerformanceKey("cc-coding", "routine"): perfRecordClass("cc-coding", "routine", 100),
		PerformanceKey("cc-fast", "routine"):   perfRecordClass("cc-fast", "routine", 10),
	}
	d = sel.Select(req, state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "a summary of another task class influenced the decision")
	assert.False(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.Contains(t, d.Performance.Reason, "no usable performance summary")
}

// TestPerformanceRecoveryNeedsTheSameEvidence proves that a recovered
// candidate is treated like any other challenger: it has to beat the current
// route by the configured threshold, on evidence that spans the sustained
// window.
func TestPerformanceRecoveryNeedsTheSameEvidence(t *testing.T) {
	policy := perfPolicy()
	policy.SustainedWindow = 15 * time.Minute
	// The recovered candidate is clearly better, so only the sustained window
	// can hold the switch back.
	policy.MinImprovementMS = 5
	sel := perfSelector(policy)
	state := perfState()
	// The route performance prefers is the fast one; the other candidate is
	// better again.
	state.Performance[PerformanceKey("cc-coding", "")] = perfRecord("cc-coding", 1)
	state.PerformanceHysteresis = PerformanceHysteresis{Route: "cc-fast"}
	// The evidence of the recovered candidate is a burst.
	burst := perfRecord("cc-coding", 1)
	burst.Span = time.Minute
	state.Performance[PerformanceKey("cc-coding", "")] = burst

	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-fast", d.SelectedAlias, "the recovery did not wait for the sustained window")
	assert.True(t, d.PerformanceInfluenced, "the preferred route did not decide the route")
	require.NotNil(t, d.Performance)
	assert.Equal(t, "sustained_window", d.Performance.Blocked)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Equal(t, "cc-fast", d.Performance.Hysteresis.Route, "the route changed without the evidence")

	// The same evidence, sustained: the recovery happens.
	sustained := perfRecord("cc-coding", 1)
	sustained.Span = 20 * time.Minute
	state.Performance[PerformanceKey("cc-coding", "")] = sustained
	d = sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "the recovery did not happen on sustained evidence")
	assert.True(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Equal(t, "cc-coding", d.Performance.Hysteresis.Route)
}

func TestPerformanceMetricIsNeverMixed(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	ttft := perfRecord("cc-fast", 10)
	ttft.Metric = performance.MetricTTFT
	state.Performance[PerformanceKey("cc-fast", "")] = ttft
	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "a different metric influenced the decision")
	assert.False(t, d.PerformanceInfluenced)
}

// TestPerformanceTruncatedEvidenceIsNotCompared proves that evidence read from
// a truncated query does not count as evidence about the configured window:
// the route the session holds is kept and the explanation names the truncation.
func TestPerformanceTruncatedEvidenceIsNotCompared(t *testing.T) {
	sel := perfSelector(perfPolicy())
	state := perfState()
	state.PerformanceTruncated = true
	state.PerformanceHysteresis = PerformanceHysteresis{Route: "cc-fast"}

	d := sel.Select(baseRequest(), state)
	assert.Equal(t, "cc-fast", d.SelectedAlias, "the truncated evidence changed the route")
	require.NotNil(t, d.Performance)
	assert.True(t, d.Performance.Considered)
	assert.Contains(t, d.Performance.Reason, "truncated")
	assert.Equal(t, "truncated", d.Performance.Blocked)
	assert.Nil(t, d.Performance.Candidate, "a truncated read must not be compared")
	assert.Nil(t, d.Performance.Base)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Equal(t, "cc-fast", d.Performance.Hysteresis.Route, "the hysteresis was reset by a truncated read")
	// A truncated read is no evidence, so the preference may not claim that it
	// broke a tie: the route was kept, not won.
	assert.False(t, d.PerformanceInfluenced, "a truncated read was reported as a performance decision")
	assert.Contains(t, strings.Join(d.Reasons, " | "), "truncated", "the audit trail does not name the truncation")
}

// perfRecordClass is a usable record for one task class.
func perfRecordClass(alias, taskClass string, score float64) PerformanceRecord {
	rec := perfRecord(alias, score)
	rec.TaskClass = taskClass
	return rec
}
