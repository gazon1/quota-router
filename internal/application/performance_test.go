package application

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// fakePerformance is the store the performance preference reads from.
type fakePerformance struct {
	recs      []store.UsageRecord
	state     store.PerformanceSessionState
	hasState  bool
	saved     []store.PerformanceSessionState
	deleted   []string
	queries   int
	lastQuery store.UsageAnalysisQuery
	queryErr  error
	stateErr  error
	saveErr   error
	deleteErr error
}

func (f *fakePerformance) QueryUsageForAnalysis(_ context.Context, q store.UsageAnalysisQuery) ([]store.UsageRecord, error) {
	f.queries++
	f.lastQuery = q
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.recs, nil
}

func (f *fakePerformance) PerformanceSession(context.Context, string) (store.PerformanceSessionState, bool, error) {
	if f.stateErr != nil {
		return store.PerformanceSessionState{}, false, f.stateErr
	}
	return f.state, f.hasState, nil
}

func (f *fakePerformance) SavePerformanceSessionState(_ context.Context, p store.PerformanceSessionState) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved = append(f.saved, p)
	f.state = p
	f.hasState = true
	return nil
}

func (f *fakePerformance) DeletePerformanceSession(_ context.Context, sessionID string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, sessionID)
	f.state = store.PerformanceSessionState{}
	f.hasState = false
	return nil
}

// performanceConfig is a configuration whose two candidates the configured
// order does not distinguish, so the performance preference may act.
func performanceConfig() config.Config {
	cfg := testConfig()
	on := true
	cfg.Catalogue.Aliases["cc-fast"] = config.Model{
		Model: "commandcode/fast:free", Deployment: "openai/fast:free", Enabled: &on,
		Capabilities: config.Capabilities{Streaming: config.CapabilitySupported},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1, "cc-fast": 1}},
	}
	cfg.Performance = config.Performance{
		Enabled:          true,
		Metric:           string(performance.MetricTotalLatency),
		Window:           24 * time.Hour,
		MinSamples:       1,
		MaxAge:           2 * time.Hour,
		MinImprovementMS: 10,
		SustainedWindow:  15 * time.Minute,
		Cooldown:         30 * time.Minute,
	}
	return cfg
}

// performanceEvents are two logical requests per candidate, spread over the
// sustained window, so both summaries are usable.
func performanceEvents(now time.Time) []store.UsageRecord {
	var out []store.UsageRecord
	for i, model := range []string{"commandcode/glyph:free", "commandcode/fast:free"} {
		for j, at := range []time.Time{now.Add(-20 * time.Minute), now.Add(-time.Minute)} {
			latency := int64(300)
			if i == 1 {
				latency = int64(50)
			}
			out = append(out, store.UsageRecord{
				Source: "test", Provider: "commandcode", Model: model, TaskClass: "coding",
				RequestID: model + string(rune('a'+j)), Attempt: 1,
				Outcome:   store.OutcomeSuccess,
				LatencyMS: &latency, ObservedAt: at,
			})
		}
	}
	return out
}

// TestPerformanceRecordsAreBuiltFromTheEvents proves that the stored events
// become the records the selector compares: keyed by the configured alias, with
// the measured value, the sample count and the span of the evidence.
func TestPerformanceRecordsAreBuiltFromTheEvents(t *testing.T) {
	cfg := performanceConfig()
	now := time.Now().UTC()
	records, groupsTruncated := performanceRecords(performanceEvents(now), cfg.RuntimeCatalogue(), cfg.RuntimeCatalogue().Performance, now)
	assert.False(t, groupsTruncated, "a complete analysis was reported as truncated")

	coding, ok := records[routing.PerformanceKey("cc-coding", "")]
	require.True(t, ok, "no record for the coding candidate")
	assert.InDelta(t, 300, coding.Score, 0.001)
	assert.Equal(t, "commandcode", coding.Provider)
	assert.Equal(t, 2, coding.Samples)
	assert.Equal(t, 19*time.Minute, coding.Span)
	assert.Equal(t, cfg.Performance.Window, coding.Window)

	fast, ok := records[routing.PerformanceKey("cc-fast", "")]
	require.True(t, ok, "no record for the fast candidate")
	assert.InDelta(t, 50, fast.Score, 0.001)

	// A group with too few samples has no record at all: the selector treats a
	// missing record as UNKNOWN, and a made-up score would be wrong.
	strict := cfg
	strict.Performance.MinSamples = 2
	records, _ = performanceRecords([]store.UsageRecord{{
		Source: "test", Provider: "commandcode", Model: "commandcode/glyph:free",
		Outcome: store.OutcomeSuccess, LatencyMS: int64Ptr(10), ObservedAt: now,
	}}, strict.RuntimeCatalogue(), strict.RuntimeCatalogue().Performance, now)
	assert.Empty(t, records, "a summary below the sample minimum became a record")
}

// TestPerformancePreferencesTheFasterCandidate proves that the route use case
// hands the evidence to the selector and that the selector uses it.
func TestPerformancePreferencesTheFasterCandidate(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{recs: performanceEvents(time.Now().UTC())}
	svc.WithPerformance(perf)

	d, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-fast", d.SelectedAlias)
	assert.True(t, d.PerformanceInfluenced)
	require.NotNil(t, d.Performance)
	assert.True(t, d.Performance.Considered)
	assert.Equal(t, "cc-fast", d.Performance.Candidate.Alias)
	assert.Equal(t, 1, perf.queries)

	// The hysteresis state the decision left behind is stored, so the next
	// decision of this session knows which route performance prefers.
	require.Len(t, perf.saved, 1)
	assert.Equal(t, "cc-fast", perf.saved[0].Route)
}

// TestPerformanceIsDisabledByDefault proves that a deployment that never
// mentions performance reads no events and explains nothing.
func TestPerformanceIsDisabledByDefault(t *testing.T) {
	cfg := testConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{recs: performanceEvents(time.Now().UTC())}
	svc.WithPerformance(perf)

	d, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", d.SelectedAlias)
	assert.Nil(t, d.Performance)
	assert.Zero(t, perf.queries, "the events were read although the preference is off")
}

// TestPerformanceFailuresDoNotFailTheRequest proves that a store that cannot
// be read leaves the request to the configured order.
func TestPerformanceFailuresDoNotFailTheRequest(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	svc.WithPerformance(&fakePerformance{queryErr: errors.New("database is gone")})

	d, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", d.SelectedAlias)
	assert.False(t, d.PerformanceInfluenced)
}

// TestPerformanceKeepsTheStoredRoute proves that the stored hysteresis state
// is read: the session keeps the route performance prefers.
func TestPerformanceKeepsTheStoredRoute(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	svc.WithPerformance(&fakePerformance{
		recs:     performanceEvents(time.Now().UTC()),
		state:    store.PerformanceSessionState{SessionID: "s1", Route: "cc-fast"},
		hasState: true,
	})

	d, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-fast", d.SelectedAlias)
	require.NotNil(t, d.Performance)
	assert.Equal(t, "cc-fast", d.Performance.Hysteresis.Route)
}

// TestPerformanceReadsTheWholeWindow proves that the routing path asks for the
// biggest read the store allows, so the evidence covers the configured window
// instead of an arbitrary subset of it.
func TestPerformanceReadsTheWholeWindow(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{recs: performanceEvents(time.Now().UTC())}
	svc.WithPerformance(perf)

	now := time.Now().UTC()
	evidence := svc.loadPerformance(context.Background(), "s1", "coding", now)
	assert.Equal(t, store.MaxUsageAnalysisLimit, perf.lastQuery.Limit, "the read used a smaller limit than the store allows")
	assert.Equal(t, now.Add(-cfg.Performance.Window).Truncate(time.Second), perf.lastQuery.Since.Truncate(time.Second))
	assert.Equal(t, now.Truncate(time.Second), perf.lastQuery.Until.Truncate(time.Second))
	assert.False(t, evidence.Truncated)
	assert.NotEmpty(t, evidence.Records)
}

// TestPerformanceTruncatedReadIsNoEvidence proves that a read that hit its
// limit is reported as truncated and produces no records: the newest events of
// the window are not evidence about the window.
func TestPerformanceTruncatedReadIsNoEvidence(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{recs: make([]store.UsageRecord, store.MaxUsageAnalysisLimit)}
	svc.WithPerformance(perf)

	evidence := svc.loadPerformance(context.Background(), "s1", "coding", time.Now().UTC())
	assert.True(t, evidence.Truncated, "a read that hit the limit was not reported as truncated")
	assert.Empty(t, evidence.Records, "a truncated read produced comparable records")
}

// TestReleaseDropsThePerformanceHysteresis proves that a released session
// leaves no routing preference behind: a session id that is used again inside
// the retention period starts without the preferred route of the old session.
func TestReleaseDropsThePerformanceHysteresis(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{recs: performanceEvents(time.Now().UTC())}
	svc.WithPerformance(perf)

	// The session settles on the faster candidate, and the hysteresis keeps it.
	d, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Equal(t, "cc-fast", d.SelectedAlias)
	require.Len(t, perf.saved, 1)
	require.Equal(t, "cc-fast", perf.saved[0].Route)

	// The session is released: its hysteresis goes with it.
	_, _, err = svc.Release(context.Background(), "s1")
	require.NoError(t, err)
	assert.Equal(t, []string{"s1"}, perf.deleted, "the released session left its hysteresis behind")

	// The same id is used again. The fast candidate is no longer faster, so
	// only an inherited preference could keep the old route.
	for i := range perf.recs {
		if perf.recs[i].Model == "commandcode/fast:free" {
			perf.recs[i].LatencyMS = int64Ptr(500)
		}
	}
	d, err = svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", d.SelectedAlias, "the new session inherited the released session's route")
	require.NotNil(t, d.Performance)
	require.NotNil(t, d.Performance.Hysteresis)
	assert.Empty(t, d.Performance.Hysteresis.Route, "the new session inherited the released session's hysteresis")
}

// TestPerformanceGroupLimitIsNoEvidence proves that an analysis that dropped
// groups is not complete evidence: an alias whose group was cut off is
// indistinguishable from an alias without data, so the routing path refuses to
// compare anything.
func TestPerformanceGroupLimitIsNoEvidence(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	now := time.Now().UTC()
	var recs []store.UsageRecord
	for i := 0; i < performance.DefaultMaxGroups+1; i++ {
		latency := int64(10)
		recs = append(recs, store.UsageRecord{
			Source: "test", Provider: "commandcode", Model: fmt.Sprintf("commandcode/m%04d:free", i),
			RequestID: fmt.Sprintf("r%04d", i), Attempt: 1,
			Outcome: store.OutcomeSuccess, LatencyMS: &latency, ObservedAt: now,
		})
	}
	svc.WithPerformance(&fakePerformance{recs: recs})

	evidence := svc.loadPerformance(context.Background(), "s1", "coding", now)
	assert.True(t, evidence.Truncated, "an analysis that dropped groups was reported as complete evidence")
	assert.Empty(t, evidence.Records, "a partial analysis produced comparable records")
}

// TestReleaseFailsWhenThePerformanceStateStays proves that a release which
// cannot delete the performance state is not reported as a successful release:
// the stale hysteresis is still there, so the session was not released.
func TestReleaseFailsWhenThePerformanceStateStays(t *testing.T) {
	cfg := performanceConfig()
	svc, _, _, _ := newTestServiceWith(cfg)
	perf := &fakePerformance{
		recs:      performanceEvents(time.Now().UTC()),
		state:     store.PerformanceSessionState{SessionID: "s1", Route: "cc-fast"},
		hasState:  true,
		deleteErr: errors.New("database is gone"),
	}
	svc.WithPerformance(perf)

	_, _, err := svc.Release(context.Background(), "s1")
	require.Error(t, err, "a release that left the performance state behind was reported as released")
	assert.Contains(t, err.Error(), "performance session state", "the error does not say what failed")
	assert.True(t, perf.hasState, "the stale hysteresis was removed anyway")
}

// newTestServiceWith is newTestService for a given configuration.
func newTestServiceWith(cfg config.Config) (*RouteService, *fakeState, *fakeAffinity, *fakeDecisions) {
	state := &fakeState{
		snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{
			healthRec("commandcode", store.Healthy),
		},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)
	return svc, state, aff, dec
}

func int64Ptr(v int64) *int64 { return &v }
