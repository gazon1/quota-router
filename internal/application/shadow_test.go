package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// fakeShadowDecisions is a decision store that also persists shadow
// evaluations, the way the real store does.
type fakeShadowDecisions struct {
	*fakeDecisions
	shadowMu   sync.Mutex
	shadowRecs []store.ShadowDecisionRecord
	shadowErr  error
	// delay is how long one write takes, and release holds a write back
	// until it is closed.
	delay   time.Duration
	release chan struct{}
	// started is closed when a write begins, so a test can wait until the
	// worker has taken an evaluation.
	started     chan struct{}
	startedOnce sync.Once
}

func (f *fakeShadowDecisions) SaveShadowDecision(ctx context.Context, r store.ShadowDecisionRecord) error {
	if f.started != nil {
		f.startedOnce.Do(func() { close(f.started) })
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.delay > 0 {
		timer := time.NewTimer(f.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.shadowMu.Lock()
	defer f.shadowMu.Unlock()
	if f.shadowErr != nil {
		return f.shadowErr
	}
	f.shadowRecs = append(f.shadowRecs, r)
	return nil
}

func (f *fakeShadowDecisions) shadow() []store.ShadowDecisionRecord {
	f.shadowMu.Lock()
	defer f.shadowMu.Unlock()
	out := make([]store.ShadowDecisionRecord, len(f.shadowRecs))
	copy(out, f.shadowRecs)
	return out
}

// newShadowService builds a route service whose decision store can also record
// shadow evaluations. The service is closed when the test ends, so the shadow
// writer leaves no goroutine behind.
func newShadowService(t *testing.T, enabled bool) (*RouteService, *fakeShadowDecisions, *fakeAffinity) {
	t.Helper()
	cfg := testConfig()
	cfg.Shadow = config.Shadow{
		MinObservationDuration:    time.Hour,
		MinCorrelatedObservations: 2,
	}
	// The shadow branch runs in shadow mode and nowhere else.
	cfg.Routing.Mode = settings.RoutingModeActive
	if enabled {
		cfg.Routing.Mode = settings.RoutingModeShadow
	}
	state := &fakeState{
		snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{
			healthRec("commandcode", store.Healthy),
			healthRec("minimax", store.Healthy),
		},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)
	t.Cleanup(svc.Close)
	return svc, dec, aff
}

// Shadow mode is off by default: a deployment that never mentions shadow
// behaves exactly as it did before.
func TestShadowDisabledRecordsNothing(t *testing.T) {
	svc, dec, _ := newShadowService(t, false)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Empty(t, dec.shadow(), "a disabled shadow branch wrote an evaluation")
}

// The shadow branch must not change what the agent is told: the live alias,
// the decision and the affinity lifecycle are the same with shadow on and
// shadow off.
func TestShadowEnabledKeepsLiveRouteIdentical(t *testing.T) {
	off, _, offAff := newShadowService(t, false)
	on, dec, onAff := newShadowService(t, true)

	offDecision, err := off.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	onDecision, err := on.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)

	assert.Equal(t, offDecision.SelectedAlias, onDecision.SelectedAlias, "the shadow branch changed the alias")
	assert.Equal(t, offDecision.SelectedProvider, onDecision.SelectedProvider, "the shadow branch changed the provider")
	assert.Equal(t, offDecision.Rejected, onDecision.Rejected, "the shadow branch changed the decision")
	assert.Equal(t, offAff.m["s1"].Alias, onAff.m["s1"].Alias, "the shadow branch changed the session pin")
	assert.Len(t, onAff.m, 1, "the shadow branch wrote a second pin")

	// The evaluation is written off the response path: closing the service
	// waits for the writer to drain the queue.
	on.Close()
	records := dec.shadow()
	require.Len(t, records, 1, "the shadow branch wrote %d evaluations, want 1", len(records))
	rec := records[0]
	assert.Equal(t, onDecision.DecisionID, rec.DecisionID, "the evaluation does not correlate to the live decision")
	assert.Equal(t, onDecision.SelectedAlias, rec.SuggestedAlias, "the suggestion differs from the live decision")
	assert.Equal(t, onDecision.SelectedAlias, rec.LiveAlias, "the live route was not recorded")
	assert.NotEqual(t, rec.DecisionID, rec.ShadowID, "the evaluation is not distinguishable from the live decision")
	assert.Equal(t, routing.PolicyVersion, rec.PolicyVersion)
	assert.NotEmpty(t, rec.ConfigFingerprint, "the evaluation does not name the configuration")
	require.NotNil(t, rec.SnapshotAt, "the evaluation does not name the state snapshot")
	assert.Equal(t, store.ShadowStatusOK, rec.Status)
}

// The shadow branch must reproduce the live decision of a request that named
// its route: the readiness report compares the suggestion with the route that
// was used, so a branch that left the override out would count every
// overridden request as a policy deviation.
func TestShadowEvaluationReproducesAnOverriddenRoute(t *testing.T) {
	svc, dec, _ := newShadowService(t, true)

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{Provider: "minimax", ModelAlias: "mm-fast"}
	got, err := svc.Route(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "mm-fast", got.SelectedAlias)

	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1, "the shadow branch wrote %d evaluations, want 1", len(records))
	assert.Equal(t, got.SelectedAlias, records[0].SuggestedAlias, "the branch did not reproduce the live decision")
	assert.Equal(t, got.SelectedProvider, records[0].SuggestedProvider, "the branch did not reproduce the live provider")
}

// A shadow write that fails is a diagnostic, not a routing error.
func TestShadowFailureDoesNotFailLiveRoute(t *testing.T) {
	svc, dec, aff := newShadowService(t, true)
	dec.shadowErr = errors.New("boom")

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err, "a failed shadow write failed the live route")
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Len(t, aff.m, 1, "the failed shadow write changed the affinity lifecycle")
}

// A slow store must not slow the live route down: the evaluation is written
// off the response path, so the agent is answered while the store is still
// busy.
func TestShadowSlowStoreDoesNotDelayTheLiveRoute(t *testing.T) {
	svc, dec, _ := newShadowService(t, true)
	dec.delay = time.Second

	start := time.Now()
	got, err := svc.Route(context.Background(), routeReq("s1"))
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Less(t, elapsed, 500*time.Millisecond, "the live route waited for the shadow store")

	require.Eventually(t, func() bool { return len(dec.shadow()) == 1 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was never written")
}

// A full queue drops the evaluation instead of waiting: the live route never
// blocks on the store, and the drop is counted.
func TestShadowWriterDropsWhenTheQueueIsFull(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 1)
	for i := range 5 {
		w.enqueue(store.ShadowDecisionRecord{ShadowID: fmt.Sprintf("shadow-%d", i)}, nil)
	}

	state := w.state()
	assert.Greater(t, state.Dropped, int64(0), "a full queue did not drop the evaluation")
	assert.Equal(t, 1, state.QueueCapacity)
	// The counters are process-local: the report must be able to say so.
	assert.Equal(t, "process", state.Scope)
	assert.False(t, state.StartedAt.IsZero(), "the writer does not say when its counters start")

	close(release)
	w.close()

	// The dropped evaluations leave no trace behind: nothing stays
	// outstanding, and the counters say what happened to every evaluation.
	state = w.state()
	assert.Equal(t, int64(0), state.Pending, "a dropped evaluation stayed outstanding")
	assert.True(t, state.OldestPendingAt.IsZero(), "a dropped evaluation kept its timestamp")
	assert.Equal(t, int64(5), state.Stored+state.Dropped,
		"an evaluation was neither written nor dropped")
}

// An evaluation the writer cannot take is dropped, and an evaluation it
// cannot write is a failure: neither leaves an outstanding evaluation behind,
// or the report would wait for a window that can never be certified.
func TestShadowWriterSettlesTheEvaluationsItCannotWrite(t *testing.T) {
	t.Run("closed writer", func(t *testing.T) {
		dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
		w := newShadowWriter(dec, 4)
		w.close()

		w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
		state := w.state()
		assert.Equal(t, int64(1), state.Dropped, "a closed writer did not drop the evaluation")
		assert.Equal(t, int64(0), state.Pending, "a closed writer left an evaluation outstanding")
		assert.True(t, state.OldestPendingAt.IsZero(), "a closed writer kept a timestamp")
	})

	t.Run("failed write", func(t *testing.T) {
		dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, shadowErr: errors.New("boom")}
		w := newShadowWriter(dec, 4)
		w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
		w.close()

		state := w.state()
		assert.Equal(t, int64(1), state.Failed, "the failed write was not counted")
		assert.Equal(t, int64(0), state.Stored, "a failed write was counted as stored")
		assert.Equal(t, int64(0), state.Pending, "the failed evaluation stayed outstanding")
		assert.True(t, state.OldestPendingAt.IsZero(), "the failed evaluation kept its timestamp")
	})
}

// Without a consistent snapshot there is nothing to suggest: the evaluation is
// recorded as unavailable, with its reason and without a suggestion.
func TestShadowRecordsUnavailableEvaluationWithoutSuggestion(t *testing.T) {
	svc, dec, _ := newShadowService(t, true)
	svc.state.(*fakeState).pollErr = errors.New("boom")

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err, "the live route succeeded without a state snapshot")

	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1, "the unavailable evaluation was not recorded")
	rec := records[0]
	assert.Equal(t, store.ShadowStatusUnavailable, rec.Status)
	assert.NotEmpty(t, rec.StatusReason, "the unavailable evaluation has no reason")
	assert.Empty(t, rec.SuggestedAlias, "an unavailable evaluation carries a suggestion")
	assert.Empty(t, rec.DecisionID, "an unavailable evaluation claims a live decision")
}

// The shadow branch stores routing metadata only: no prompt, no transcript, no
// credential.
func TestShadowPersistsNoPromptOrSecret(t *testing.T) {
	svc, dec, _ := newShadowService(t, true)

	req := routeReq("s1")
	req.TaskClass = routing.TaskCoding
	req.Preference = &routing.RoutePreference{ModelAlias: "cc-coding"}
	_, err := svc.Route(context.Background(), req)
	require.NoError(t, err)

	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1)
	forbidden := []string{"prompt", "history", "messages", "tool_args", "api_key", "sk-"}
	for _, rec := range records {
		blob := rec.Payload + rec.Reason + rec.TaskClass + rec.RequestedAlias + rec.SessionID
		for _, word := range forbidden {
			assert.NotContains(t, strings.ToLower(blob), word, "the shadow record carries %q", word)
		}
	}
}

// fakeShadowStore serves the report from in-memory records.
type fakeShadowStore struct {
	records []store.ShadowDecisionRecord
	usage   []store.UsageRecord
}

func (f *fakeShadowStore) ShadowDecisions(_ context.Context, since, until time.Time, limit int) ([]store.ShadowDecisionRecord, error) {
	out := make([]store.ShadowDecisionRecord, 0, len(f.records))
	for _, rec := range f.records {
		if !since.IsZero() && rec.CreatedAt.Before(since) {
			continue
		}
		if !until.IsZero() && rec.CreatedAt.After(until) {
			continue
		}
		out = append(out, rec)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// QueryUsageRecords mirrors the store: the decision filter and the row limit
// are applied by the query, so an unrelated event cannot crowd out the events
// of a decision that was named.
func (f *fakeShadowStore) QueryUsageRecords(_ context.Context, q store.UsageQuery) ([]store.UsageRecord, error) {
	out := make([]store.UsageRecord, 0, len(f.usage))
	for _, ev := range f.usage {
		if len(q.DecisionIDs) > 0 {
			found := false
			for _, id := range q.DecisionIDs {
				if ev.DecisionID == id {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		out = append(out, ev)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ObservedAt.After(out[j].ObservedAt) })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// awaitSignal waits for a signal with a bound. A test that waits for
// something that never comes fails with a message instead of hanging.
func awaitSignal[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// awaitSignalWithBound waits for a condition with a bound, polling it. It is
// for the conditions a channel cannot signal, such as a lock another goroutine
// holds.
func awaitSignalWithBound(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// shadowFixture builds one persisted evaluation of a decision that selected
// the given alias, with the live route behind it.
func shadowFixture(t *testing.T, id, suggested, live string, at time.Time) store.ShadowDecisionRecord {
	t.Helper()
	decision := routing.Decision{
		PolicyVersion:      routing.PolicyVersion,
		DecisionID:         id,
		SelectedAlias:      suggested,
		SelectedProvider:   "commandcode",
		SelectedReasonCode: routing.ReasonSelectedByPreference,
		Candidates: []routing.CandidateEvaluation{{
			Alias:            suggested,
			Provider:         "commandcode",
			QuotaState:       "AVAILABLE",
			QuotaObservedAt:  &at,
			HealthState:      "HEALTHY",
			HealthObservedAt: &at,
			EliminatedStage:  "",
		}},
	}
	if suggested != live {
		decision.Rejected = []routing.RejectedCandidate{{
			Alias:    live,
			Provider: "minimax",
			Stage:    "subscription_quota",
			Code:     routing.ReasonQuotaExhausted,
			Reason:   "quota exhausted",
		}}
	}
	// A decision that selected nothing has no reason code of a selection:
	// it names the condition that left it without a route instead. The record
	// and the payload have to agree about it, and a record that names a
	// reason the payload does not contradicts the payload.
	//
	// The candidates of such a decision are the ones the policy eliminated:
	// a decision that found no route carries no candidate with no name and no
	// provider, because the selector never produced one.
	suggestedProvider := "commandcode"
	liveProvider := "commandcode"
	if suggested == "" {
		decision.SelectedAlias = ""
		decision.SelectedProvider = ""
		decision.SelectedReasonCode = ""
		decision.NoRouteReasonCode = routing.ReasonNoEligibleCandidate
		decision.NoRouteReason = "no eligible candidate after all decision stages"
		suggestedProvider = ""
		decision.Candidates = nil
		for _, rej := range decision.Rejected {
			decision.Candidates = append(decision.Candidates, routing.CandidateEvaluation{
				Alias:            rej.Alias,
				Provider:         rej.Provider,
				EliminatedStage:  rej.Stage,
				ReasonCode:       rej.Code,
				Reason:           rej.Reason,
				QuotaState:       "AVAILABLE",
				QuotaObservedAt:  &at,
				HealthState:      "HEALTHY",
				HealthObservedAt: &at,
			})
		}
	}
	if live == "" {
		liveProvider = ""
	}
	reasonCode, reason := decision.ResultReason()
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	snapshot := at
	return store.ShadowDecisionRecord{
		ShadowID:          "shadow-" + id,
		DecisionID:        id,
		SessionID:         "s1",
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: shadowFingerprint(),
		SuggestedAlias:    suggested,
		SuggestedProvider: suggestedProvider,
		LiveAlias:         live,
		LiveProvider:      liveProvider,
		ReasonCode:        string(reasonCode),
		Reason:            reason,
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshot,
		Payload:           string(payload),
		CreatedAt:         at,
	}
}

// shadowFixtureFromDecision builds the record of an evaluation from the
// decision the policy really made. The record and the payload are two copies
// of one evaluation, so the record is built from the decision itself: what
// the selector produced, and not a shape the test made up.
func shadowFixtureFromDecision(t *testing.T, decision routing.Decision, liveAlias, liveProvider string, at time.Time) store.ShadowDecisionRecord {
	t.Helper()
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	reasonCode, reason := decision.ResultReason()
	snapshot := at
	return store.ShadowDecisionRecord{
		ShadowID:          "shadow-" + decision.DecisionID,
		DecisionID:        decision.DecisionID,
		SessionID:         "s1",
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: shadowFingerprint(),
		SuggestedAlias:    decision.SelectedAlias,
		SuggestedProvider: decision.SelectedProvider,
		LiveAlias:         liveAlias,
		LiveProvider:      liveProvider,
		ReasonCode:        string(reasonCode),
		Reason:            reason,
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshot,
		Payload:           string(payload),
		CreatedAt:         at,
	}
}

// noRouteDecision is what the selector makes when no candidate survives the
// hard constraints: it names the candidates it eliminated and the condition
// that left the request without a route.
func noRouteDecision(t *testing.T) routing.Decision {
	t.Helper()
	cfg := config.Default()
	off := false
	cfg.Catalogue.Aliases = map[string]config.Model{
		"cc-coding": {Model: "commandcode/glyph:free", Deployment: "openai/glyph:free", Enabled: &off},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1}},
	}
	cfg.Routing.Mode = settings.RoutingModeActive
	selector := routing.Selector{Catalogue: cfg.RuntimeCatalogue(), Mode: settings.RoutingModeActive}
	return selector.Select(
		routing.RouteRequest{Version: 1, SessionID: "s1", Capabilities: &routing.RequiredCapabilities{}},
		routing.SelectState{},
	)
}

// shadowOverrideFixture builds one persisted evaluation of a request that
// named its own route with an explicit override.
func shadowOverrideFixture(t *testing.T, id, alias, provider string, at time.Time) store.ShadowDecisionRecord {
	t.Helper()
	decision := routing.Decision{
		PolicyVersion:      routing.PolicyVersion,
		DecisionID:         id,
		SelectedAlias:      alias,
		SelectedProvider:   provider,
		SelectedReasonCode: routing.ReasonSelectedByOverride,
		OverrideRequested:  true,
		OverrideApplied:    true,
		OverrideReasonCode: routing.ReasonSelectedByOverride,
		Request: routing.RouteRequest{
			SessionID: "s1",
			Override:  &routing.ManualOverride{Provider: provider, ModelAlias: alias},
		},
		Candidates: []routing.CandidateEvaluation{{
			Alias:            alias,
			Provider:         provider,
			QuotaState:       "AVAILABLE",
			QuotaObservedAt:  &at,
			HealthState:      "HEALTHY",
			HealthObservedAt: &at,
		}},
	}
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	snapshot := at
	return store.ShadowDecisionRecord{
		ShadowID:          "shadow-" + id,
		DecisionID:        id,
		SessionID:         "s1",
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: shadowFingerprint(),
		SuggestedAlias:    alias,
		SuggestedProvider: provider,
		LiveAlias:         alias,
		LiveProvider:      provider,
		OverrideRequested: true,
		ReasonCode:        string(routing.ReasonSelectedByOverride),
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshot,
		Payload:           string(payload),
		CreatedAt:         at,
	}
}

// shadowFingerprint is the fingerprint of the configuration the report runs
// with: the evidence of a window has to match the configuration that is
// deployed.
func shadowFingerprint() string {
	return routing.ConfigFingerprint(shadowConfig().RuntimeCatalogue())
}

func shadowConfig() config.Config {
	cfg := config.Default()
	cfg.Shadow = config.Shadow{
		MinObservationDuration:    time.Hour,
		MinCorrelatedObservations: 2,
	}
	cfg.Routing.Mode = settings.RoutingModeShadow
	return cfg
}

// A request that named its own route answers no policy question: the route
// came from the caller, not from the policy. Traffic that is entirely made of
// such requests must not be able to produce a passing report, however
// consistently the overrides match the routes that were used.
func TestShadowReportCannotPassOnOverrideBackedTraffic(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	records := []store.ShadowDecisionRecord{}
	usage := []store.UsageRecord{}
	for i := range 5 {
		at := first.Add(time.Duration(i) * 30 * time.Minute)
		id := fmt.Sprintf("d%d", i)
		records = append(records, shadowOverrideFixture(t, id, "mm-fast", "minimax", at))
		// The override matched the route that was used, every time.
		usage = append(usage, store.UsageRecord{
			RequestID: "r" + id, Attempt: 1, Provider: "minimax", Model: "mm-fast",
			Outcome: store.OutcomeSuccess, DecisionID: id, ObservedAt: at,
		})
	}
	fake := &fakeShadowStore{records: records, usage: usage}
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: first.Add(-2 * time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: first.Add(4 * time.Hour),
	})
	require.NoError(t, err)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"override-backed traffic produced a passing report: reasons=%v", report.Readiness.Reasons)

	// The evaluations are kept — they are the audit record of what the
	// callers asked for — but they are no evidence.
	assert.Equal(t, 5, report.Totals.Evaluations)
	assert.Equal(t, 5, report.Totals.Completed)
	assert.Equal(t, 5, report.Totals.OverrideBacked)
	assert.Equal(t, 0, report.Totals.PolicyEvidence)
	assert.Equal(t, 0, report.Totals.Correlated, "an override-backed evaluation was counted as policy evidence")
	assert.Empty(t, report.Recommendations, "an override-backed evaluation reached the recommendation distribution")
	assert.Equal(t, 0, report.Comparison.Matched)
	assert.Equal(t, 0, report.Comparison.Mismatched)
	assert.Empty(t, report.ActualRoutes, "an override-backed evaluation reached the outcome summaries")

	var evidence *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "policy_evidence" {
			evidence = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, evidence, "the report has no policy evidence gate")
	assert.False(t, evidence.Met)
	assert.Contains(t, evidence.Observed, "5 were excluded", "the gate does not report the excluded evaluations")
}

// The evaluations of overridden requests are excluded from the evidence, and
// the evaluations of requests the policy routed are not: the exclusion is
// selective.
func TestShadowReportKeepsPolicyEvidenceBesideOverrideBackedEvaluations(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	policy := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	override := shadowOverrideFixture(t, "d2", "mm-fast", "minimax", at)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{policy, override},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r2", Attempt: 1, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 2, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.OverrideBacked)
	assert.Equal(t, 1, report.Totals.PolicyEvidence)
	assert.Equal(t, 1, report.Totals.Correlated)
	require.Len(t, report.Recommendations, 1)
	assert.Equal(t, "cc-coding", report.Recommendations[0].Alias)
	assert.InDelta(t, 1.0, report.Recommendations[0].Share, 0.0001)
	require.Len(t, report.ActualRoutes, 1)
	assert.Equal(t, "cc-coding", report.ActualRoutes[0].Alias)
}

// The classification does not depend on one source alone: a record that says
// in any of its sources that the request named its route is excluded from the
// evidence. A record that contradicts itself about the override is not
// evidence either way, and counting it would be the unsafe choice.
func TestShadowReportExcludesAnEvaluationThatAnySourceCallsOverrideBacked(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)

	// The payload names the override, the record's reason code does not.
	payloadOnly := shadowOverrideFixture(t, "d1", "mm-fast", "minimax", at)
	payloadOnly.OverrideRequested = false
	payloadOnly.ReasonCode = string(routing.ReasonSelectedByPreference)

	// The record's reason code names the override, the payload does not.
	reasonOnly := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	reasonOnly.ReasonCode = string(routing.ReasonSelectedByOverride)

	// The payload cannot be read, and the reason code names the override.
	unreadable := shadowFixture(t, "d3", "cc-coding", "cc-coding", at)
	unreadable.ReasonCode = string(routing.ReasonSelectedByOverride)
	unreadable.Payload = `{"decision_id": "d3"`

	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{payloadOnly, reasonOnly, unreadable},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
			{RequestID: "r3", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d3", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 3, report.Totals.Completed)
	assert.Equal(t, 3, report.Totals.OverrideBacked,
		"an evaluation that one of its sources calls override backed was counted as evidence")
	assert.Equal(t, 0, report.Totals.PolicyEvidence, "an override-backed evaluation was counted as policy evidence")
	assert.Equal(t, 0, report.Totals.Correlated, "an override-backed evaluation was counted as a correlated observation")
	assert.Empty(t, report.Recommendations, "an override-backed evaluation reached the recommendation distribution")
	assert.Equal(t, 1, report.Totals.Unreadable,
		"the evaluation whose payload cannot be read was not counted as unreadable")
}

// The gate on the configuration that is running is three separate demands, and
// each of them has to hold on its own: one configuration, and that
// configuration is the deployed one.
func TestShadowReportConfigConsistencyGateHoldsOnItsOwn(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)

	gate := func(t *testing.T, records []store.ShadowDecisionRecord) *ShadowGate {
		t.Helper()
		fake := &fakeShadowStore{records: records}
		svc := NewShadowReportService(shadowConfig(), fake, fake)
		report, err := svc.Report(context.Background(), ShadowReportRequest{})
		require.NoError(t, err)
		for i := range report.Readiness.Gates {
			if report.Readiness.Gates[i].Name == "config_consistency" {
				return &report.Readiness.Gates[i]
			}
		}
		t.Fatal("the report has no configuration consistency gate")
		return nil
	}

	current := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	stale := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	stale.ConfigFingerprint = "a-configuration-that-is-no-longer-deployed"

	// One configuration, and it is the one that is running: the gate is met.
	assert.True(t, gate(t, []store.ShadowDecisionRecord{current}).Met,
		"the gate refuses a window collected under the running configuration")

	// One configuration, and it is not the one that is running: the gate is
	// not met.
	assert.False(t, gate(t, []store.ShadowDecisionRecord{stale}).Met,
		"the gate accepts a window collected under another configuration")

	// Two configurations: the gate is not met.
	assert.False(t, gate(t, []store.ShadowDecisionRecord{current, stale}).Met,
		"the gate accepts a window that mixes two configurations")
}

// The span of the evidence is the span of the evaluations that carry
// evidence. A failed evaluation observed nothing, and an evaluation of a
// request that named its route says nothing about the policy: neither of
// them may stretch the window the duration gate is measured on.
func TestShadowReportDoesNotStretchTheEvidenceSpanWithEvaluationsThatCarryNoEvidence(t *testing.T) {
	now := time.Now().UTC()

	// A failed evaluation from two days ago.
	failed := shadowFixture(t, "d0", "cc-coding", "cc-coding", now.Add(-48*time.Hour))
	failed.Status = store.ShadowStatusUnavailable

	// Two successful policy evaluations in the last minute.
	first := shadowFixture(t, "d1", "cc-coding", "cc-coding", now.Add(-time.Minute))
	second := shadowFixture(t, "d2", "cc-coding", "cc-coding", now)

	// An override-backed evaluation from a day ago.
	overridden := shadowOverrideFixture(t, "d3", "mm-fast", "minimax", now.Add(-24*time.Hour))

	// An evaluation from a day and a half ago whose payload cannot be read.
	unreadable := shadowFixture(t, "d4", "cc-coding", "cc-coding", now.Add(-36*time.Hour))
	unreadable.Payload = `{"decision_id": "d4`

	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{failed, first, second, overridden, unreadable},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: now.Add(-time.Minute)},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: now},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: now.Add(-72 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 5, report.Totals.Evaluations)
	assert.Equal(t, 4, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.Unavailable)
	assert.Equal(t, 1, report.Totals.OverrideBacked)
	assert.Equal(t, 1, report.Totals.Unreadable)
	assert.Equal(t, 2, report.Totals.PolicyEvidence)
	assert.Less(t, report.Window.ObservationSpanSeconds, int64(3600),
		"an evaluation that carries no evidence stretched the span of the evidence")

	var duration *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "observation_duration" {
			duration = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, duration, "the report has no observation duration gate")
	assert.False(t, duration.Met,
		"the duration gate is met by evaluations that carry no evidence")
}

// The evaluation of an overridden request says that the request named its
// route: the report has to be able to tell it from a policy evaluation.
func TestShadowRecordMarksAnOverriddenRequest(t *testing.T) {
	svc, dec, _ := newShadowService(t, true)

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{Provider: "minimax", ModelAlias: "mm-fast"}
	_, err := svc.Route(context.Background(), req)
	require.NoError(t, err)

	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1)
	decision, ok := shadowPayload(records[0])
	require.True(t, ok, "the evaluation does not carry the decision it evaluated")
	assert.True(t, decision.OverrideRequested, "the evaluation does not say that the request named its route")
	require.NotNil(t, decision.Request.Override)
	assert.Equal(t, "mm-fast", decision.Request.Override.ModelAlias)
	// The record says so beside the payload too, so the classification of the
	// evaluation survives a payload that cannot be read.
	assert.True(t, records[0].OverrideRequested, "the record does not carry the override marker")
}

// A refused override is not evidence either, and the report must believe the
// record even when the payload cannot be read: a decision whose payload was
// damaged must never be counted as evidence about the policy.
func TestShadowReportDoesNotCountAnUnreadableOverrideAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowOverrideFixture(t, "d1", "mm-fast", "minimax", at)
	// A refused override selects nothing, so its reason code is the refusal.
	rec.ReasonCode = string(routing.ReasonOverrideAffinityConflict)
	// The payload is damaged: the record has to carry the marker alone.
	rec.Payload = `{"decision_id": "d1"`
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{rec},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"an override-backed evaluation produced a passing report: reasons=%v", report.Readiness.Reasons)
	assert.Equal(t, 1, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.OverrideBacked, "the record did not classify the evaluation as override backed")
	assert.Equal(t, 0, report.Totals.PolicyEvidence, "an override-backed evaluation was counted as policy evidence")
	assert.Equal(t, 0, report.Totals.Correlated, "an override-backed evaluation was counted as a correlated observation")
	assert.Empty(t, report.Recommendations, "an override-backed evaluation reached the recommendation distribution")
}

// A window whose evidence is otherwise sufficient still cannot be certified
// while one of its evaluations cannot be read — not even when that evaluation
// is also override-backed. The two questions are independent: naming the route
// does not make the record readable.
func TestShadowReportCountsAnUnreadableOverrideAsUnreadable(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	broken := shadowOverrideFixture(t, "d3", "mm-fast", "minimax", second)
	// The payload is damaged: the record has to carry the marker alone.
	broken.Payload = `{"decision_id": "d3`
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
			broken,
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: first.Add(-2 * time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"a window with an unreadable evaluation produced a passing report: reasons=%v", report.Readiness.Reasons)
	assert.Equal(t, 3, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.OverrideBacked)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"an unreadable override-backed evaluation was not counted as unreadable")
	assert.Equal(t, 2, report.Totals.PolicyEvidence)

	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met, "the report does not report the evaluation it could not read")
	assert.Contains(t, completeness.Observed, "1 evaluations could not be read",
		"the gate does not report the evaluations it could not read")

	// The evaluation is one excluded evaluation under two reasons, so the
	// number of the excluded evaluations is not the sum of the two totals.
	var evidence *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "policy_evidence" {
			evidence = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, evidence, "the report has no policy evidence gate")
	assert.Contains(t, evidence.Observed, "1 were excluded",
		"the gate does not report the excluded evaluations")
}

// A payload that decodes into nothing is not a decision: "null" and "{}" are
// valid JSON that says nothing about what the policy evaluated, so the record
// cannot be read and cannot be evidence.
func TestShadowReportDoesNotCountAnEmptyPayloadAsEvidence(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	for _, payload := range []string{`null`, `{}`, `[]`, `{"policy_version":"routing.v1"}`} {
		t.Run(payload, func(t *testing.T) {
			empty := shadowFixture(t, "d3", "cc-coding", "cc-coding", second)
			empty.Payload = payload
			fake := &fakeShadowStore{
				records: []store.ShadowDecisionRecord{
					shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
					shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
					empty,
				},
				usage: []store.UsageRecord{
					{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
					{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
				},
			}
			svc := NewShadowReportService(shadowConfig(), fake, fake).
				WithWriterStats(fakeWriterState{started: first.Add(-2 * time.Hour)})

			report, err := svc.Report(context.Background(), ShadowReportRequest{
				Since: first.Add(-time.Hour),
				Until: second.Add(time.Hour),
			})
			require.NoError(t, err)
			assert.Equal(t, 1, report.Totals.Unreadable,
				"a payload that holds no decision was counted as readable")
			assert.Equal(t, 2, report.Totals.PolicyEvidence)
			assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
				"a window with an unreadable evaluation produced a passing report: reasons=%v", report.Readiness.Reasons)
		})
	}
}

// A payload that names a policy version and an id, but holds no result, is
// not a decision: it says which decision it claims to be and nothing about
// what the policy decided, so it cannot stand in for evidence.
func TestShadowReportDoesNotCountAnIdentityOnlyPayloadAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "", "", at)
	rec.SuggestedProvider = ""
	rec.Payload = `{"policy_version":"routing.v1","decision_id":"d1"}`
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{rec},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a payload that holds no result was counted as readable")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a payload that holds no result was counted as policy evidence")
	assert.Empty(t, report.Recommendations,
		"a payload that holds no result reached the recommendation distribution")
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"a window with an identity-only payload produced a passing report: reasons=%v", report.Readiness.Reasons)
}

// A decision that found no eligible candidate is a decision: it names the
// condition that left the request without a route. It is read, it is evidence,
// and the no-route recommendation it stands for is preserved.
func TestShadowReportReadsANoRouteDecisionAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "", "", at)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{rec},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Completed)
	assert.Equal(t, 0, report.Totals.Unreadable,
		"a decision that found no route was counted as unreadable")
	assert.Equal(t, 1, report.Totals.PolicyEvidence,
		"a decision that found no route was not counted as policy evidence")
	require.Len(t, report.Recommendations, 1)
	assert.True(t, report.Recommendations[0].NoRoute,
		"the no-route recommendation was not preserved")
	assert.Equal(t, 1, report.Recommendations[0].Count)
}

// The record of an evaluation is built from the decision the policy made, and
// the report reads such a record as evidence: a decision that found no
// eligible candidate names the candidates it eliminated and the condition
// that left the request without a route, and the record carries the same
// thing.
func TestShadowReportReadsANoRouteEvaluationTheSelectorMade(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	decision := noRouteDecision(t)
	require.Equal(t, routing.ReasonNoEligibleCandidate, decision.NoRouteReasonCode,
		"the selector did not name the condition that left the request without a route")
	require.NotEmpty(t, decision.Candidates,
		"the selector did not name the candidates it eliminated")
	rec := shadowFixtureFromDecision(t, decision, "cc-coding", "commandcode", at)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Totals.Unreadable,
		"the record of a decision the selector made was counted as unreadable: %v", report.Totals.UnreadableReasons)
	assert.Equal(t, 1, report.Totals.PolicyEvidence,
		"the record of a decision the selector made was not counted as policy evidence")
	require.Len(t, report.Recommendations, 1)
	assert.True(t, report.Recommendations[0].NoRoute,
		"the no-route recommendation of the selector was not preserved")
}

// The reason of a no-route decision is part of the evaluation: the record
// says why the policy found no route, and the payload says it too. A record
// that lost the reason contradicts the payload, and it cannot be read.
func TestShadowReportDoesNotCountARecordThatLostItsNoRouteReasonAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "", "", at)
	// The reason of the no-route decision is gone from the record, and the
	// payload still carries it.
	rec.ReasonCode = ""
	rec.Reason = ""
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a record that lost the reason of its no-route decision was counted as readable")
	assert.Equal(t, map[string]int{UnreadableIdentityMismatch: 1}, report.Totals.UnreadableReasons,
		"the report does not say that the record contradicts its payload about the reason")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a record that lost the reason of its no-route decision was counted as policy evidence")
}

// A payload that contradicts the record it was stored with cannot be read:
// the suggestion the record carries and the one the payload holds have to be
// the same selection.
func TestShadowReportDoesNotCountAPayloadThatContradictsTheRecordAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	rec.SuggestedAlias = "another-coding"
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{rec},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a payload that contradicts its record was counted as readable")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a payload that contradicts its record was counted as policy evidence")
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"a window with a contradictory payload produced a passing report: reasons=%v", report.Readiness.Reasons)
}

// An evaluation whose payload cannot be read says nothing about the policy:
// the report cannot know what it observed, so it is no evidence, and the
// report says that it is there.
func TestShadowReportDoesNotCountAnUnreadableEvaluationAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	rec.Payload = `{"decision_id": "d1"`
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{rec},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"an unreadable evaluation produced a passing report: reasons=%v", report.Readiness.Reasons)
	assert.Equal(t, 1, report.Totals.Completed)
	assert.Equal(t, 1, report.Totals.Unreadable)
	assert.Equal(t, 0, report.Totals.PolicyEvidence, "an unreadable evaluation was counted as policy evidence")
	assert.Equal(t, 0, report.Totals.Correlated, "an unreadable evaluation was counted as a correlated observation")
	assert.Empty(t, report.Recommendations, "an unreadable evaluation reached the recommendation distribution")

	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met, "the report does not report the evaluation it could not read")
	assert.Contains(t, completeness.Observed, "1 evaluations could not be read",
		"the gate does not report the evaluations it could not read")
}

// An evaluation that cannot be read says why: the report names the reason it
// is not evidence, so an operator knows what to fix.
func TestShadowReportNamesTheReasonAnEvaluationCannotBeRead(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)

	missing := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	missing.Payload = ""

	malformed := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	malformed.Payload = `{"decision_id": "d2"`

	noIdentity := shadowFixture(t, "d3", "cc-coding", "cc-coding", at)
	noIdentity.Payload = `{"selected_alias": "cc-coding"}`

	noResult := shadowFixture(t, "d4", "cc-coding", "cc-coding", at)
	noResult.Payload = `{"policy_version": "v1", "decision_id": "d4"}`

	mismatch := shadowFixture(t, "d5", "cc-coding", "cc-coding", at)
	mismatch.SuggestedAlias = "another-coding"

	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{missing, malformed, noIdentity, noResult, mismatch},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 5, report.Totals.Unreadable)
	assert.Equal(t, map[string]int{
		UnreadableMissingPayload:   1,
		UnreadableMalformedPayload: 1,
		UnreadableNoIdentity:       1,
		UnreadableNoResult:         1,
		UnreadableIdentityMismatch: 1,
	}, report.Totals.UnreadableReasons,
		"the report does not say why the evaluations could not be read")

	completeness := gateByName(t, report, "evidence_completeness")
	assert.Contains(t, completeness.Observed, "1 missing_payload",
		"the gate does not name the reasons the evaluations could not be read")
}

// The payload and the record are two copies of the same evaluation, so they
// have to agree about it. A record whose columns contradict its payload cannot
// be read: the report does not know what the policy decided, so the evaluation
// is no evidence about the policy.
func TestShadowReportDoesNotCountARecordThatContradictsItsPayloadAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	for name, corrupt := range map[string]func(rec *store.ShadowDecisionRecord){
		"policy version": func(rec *store.ShadowDecisionRecord) { rec.PolicyVersion = "routing.v0" },
		"decision id":    func(rec *store.ShadowDecisionRecord) { rec.DecisionID = "another-decision" },
		"reason code":    func(rec *store.ShadowDecisionRecord) { rec.ReasonCode = "another_reason" },
		"reason":         func(rec *store.ShadowDecisionRecord) { rec.Reason = "another prose" },
	} {
		t.Run(name, func(t *testing.T) {
			rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
			corrupt(&rec)
			fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
			svc := NewShadowReportService(shadowConfig(), fake, fake)

			report, err := svc.Report(context.Background(), ShadowReportRequest{})
			require.NoError(t, err)
			assert.Equal(t, 1, report.Totals.Unreadable,
				"a record that contradicts its payload was counted as readable")
			assert.Equal(t, map[string]int{UnreadableIdentityMismatch: 1}, report.Totals.UnreadableReasons,
				"the report does not say that the payload contradicts the record")
			assert.Equal(t, 0, report.Totals.PolicyEvidence,
				"a record that contradicts its payload was counted as policy evidence")
		})
	}
}

// A branch that suggested another route has an id of its own: the payload
// names the decision the branch made, and the record names the live decision
// the evaluation belongs to. The two ids differ and the record is not
// contradicting itself, so the evaluation stays evidence.
func TestShadowReportReadsABranchThatSuggestedAnotherRoute(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "mm-fast", "cc-coding", at)
	var decision routing.Decision
	require.NoError(t, json.Unmarshal([]byte(rec.Payload), &decision))
	decision.DecisionID = "branch-decision"
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	rec.Payload = string(payload)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Totals.Unreadable,
		"a branch that suggested another route was counted as unreadable")
	assert.Equal(t, 1, report.Totals.PolicyEvidence,
		"a branch that suggested another route was not counted as policy evidence")
}

// The record and the payload are two copies of the same evaluation, and both
// of them can be changed together. The shadow id is the third copy: it is
// built from the live decision id, so it carries that id. A record whose
// decision id was changed together with its payload is caught by the shadow
// id, and it is not evidence about the policy.
func TestShadowReportDoesNotCountARecordWhoseShadowIDDoesNotCarryItsDecisionIDAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	// The decision id of the record and the decision id of the payload are
	// changed together: the two copies agree with each other.
	var decision routing.Decision
	require.NoError(t, json.Unmarshal([]byte(rec.Payload), &decision))
	decision.DecisionID = "d2"
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	rec.Payload = string(payload)
	rec.DecisionID = "d2"
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a record whose shadow id does not carry its decision id was counted as readable")
	assert.Equal(t, map[string]int{UnreadableIdentityMismatch: 1}, report.Totals.UnreadableReasons,
		"the report does not say that the record contradicts itself about its identity")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a record whose shadow id does not carry its decision id was counted as policy evidence")
}

// The shadow id carries the decision id in full: it is the decision id
// behind the fixed "shadow-" prefix and nothing else. A shadow id that only
// ends with the decision id carries an id of its own in front of it, so it
// names another evaluation, and a record that names two evaluations is not
// evidence about either of them.
func TestShadowReportDoesNotCountARecordWhoseShadowIDOnlyEndsWithItsDecisionIDAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "123456", "cc-coding", "cc-coding", at)
	rec.ShadowID = "shadow-decision-123456"
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a record whose shadow id is more than its decision id was counted as readable")
	assert.Equal(t, map[string]int{UnreadableIdentityMismatch: 1}, report.Totals.UnreadableReasons,
		"the report does not say that the record contradicts itself about its identity")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a record whose shadow id is more than its decision id was counted as policy evidence")
}

// The result of a decision is one of two: the route it selected, or the
// condition that left the request without one. A record whose payload names
// both says that a route was chosen and that none was found, so it does not
// say what the policy did and it is not evidence about it.
func TestShadowReportDoesNotCountARecordWhosePayloadCarriesBothResultsAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	var decision routing.Decision
	require.NoError(t, json.Unmarshal([]byte(rec.Payload), &decision))
	decision.NoRouteReasonCode = routing.ReasonNoEligibleCandidate
	decision.NoRouteReason = "no eligible candidate after all decision stages"
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	rec.Payload = string(payload)
	// The record carries the same contradictory result, so the two copies
	// agree with each other: only the shape of the result tells them apart.
	rec.ReasonCode = string(routing.ReasonNoEligibleCandidate)
	rec.Reason = "no eligible candidate after all decision stages"
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"a record whose payload carries both results was counted as readable")
	assert.Equal(t, map[string]int{UnreadableIdentityMismatch: 1}, report.Totals.UnreadableReasons,
		"the report does not say that the record contradicts itself about its result")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"a record whose payload carries both results was counted as policy evidence")
}

// An evaluation of a request that was refused before the policy ran holds no
// outcome: the decision names the refusal and nothing else. Such an
// evaluation stays in the record as the audit trail of the refusal, and it is
// not evidence about the policy: there was no policy result to observe.
func TestShadowReportDoesNotCountAnEvaluationWithoutAResultAsEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	decision := routing.Decision{
		PolicyVersion: routing.PolicyVersion,
		DecisionID:    "d1",
		Reasons:       []string{"request invalid: version must be 1, got 0"},
	}
	rec := shadowFixtureFromDecision(t, decision, "", "", at)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Unreadable,
		"an evaluation without a result was counted as readable")
	assert.Equal(t, map[string]int{UnreadableNoResult: 1}, report.Totals.UnreadableReasons,
		"the report does not say that the evaluation holds no result")
	assert.Equal(t, 0, report.Totals.PolicyEvidence,
		"an evaluation without a result was counted as policy evidence")
}

// The report either sees an evaluation of its window as outstanding, or the
// evaluation is outside the window: an evaluation that belongs to the window
// and is in neither the store nor the outstanding list is a hole in the
// evidence.
//
// The writer stamps an evaluation when it registers it, so an evaluation the
// report missed cannot belong to the window the report closed before it read
// the state. The test decides the race instead of waiting for it: the
// evaluation is accepted while the report reads the store, that is, after the
// report read the writer state.
func TestShadowReportEitherSeesTheEvaluationAsOutstandingOrSeesItOutsideTheWindow(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 4)
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseWrite()
		w.close()
	})

	accepted := make(chan struct{})
	reader := &racingStore{
		fakeShadowStore: &fakeShadowStore{},
		accept: func() {
			w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
			close(accepted)
		},
	}
	svc := NewShadowReportService(shadowConfig(), reader, reader).WithWriterStats(writerStats{w})

	// The window opens when the writer started, so the evaluation the reader
	// accepts belongs to it if its stamp says so.
	report, err := svc.Report(context.Background(), ShadowReportRequest{Since: w.started})
	require.NoError(t, err)
	awaitSignal(t, accepted, "the reader to accept the evaluation")

	assert.Equal(t, int64(0), report.Writer.Pending,
		"the report saw an evaluation it had read the state before")
	assert.Equal(t, 0, report.Window.EvaluationsRead,
		"the report read an evaluation it had accepted after the read")

	// The evaluation was written after the report read the store, so the
	// window the report certified does not hold it: its stamp lies after the
	// window the report closed.
	releaseWrite()
	require.Eventually(t, func() bool { return len(dec.shadow()) == 1 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was not written")
	records := dec.shadow()
	require.Len(t, records, 1)
	assert.False(t, records[0].CreatedAt.Before(report.Window.Until),
		"an evaluation the report missed belongs to the window it certified")
}

// The evidence must describe the configuration that is deployed: a window
// collected under a configuration that has changed since describes a policy
// that is no longer running, and it cannot be read as evidence about it.
func TestShadowReportFailsWhenTheEvidenceIsFromAnotherConfiguration(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	stale := shadowFixture(t, "d1", "cc-coding", "cc-coding", first)
	stale.ConfigFingerprint = "a-configuration-that-is-no-longer-deployed"
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			stale,
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: first.Add(-2 * time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status,
		"evidence from another configuration produced a passing report: reasons=%v", report.Readiness.Reasons)
	var consistency *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "config_consistency" {
			consistency = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, consistency, "the report has no configuration consistency gate")
	assert.False(t, consistency.Met)
	assert.Equal(t, shadowFingerprint(), report.Policy.CurrentConfigFingerprint,
		"the report does not name the configuration that is running")
}

// The report over a thin window says so: it does not call the evidence
// sufficient.
func TestShadowReportInsufficientDataForSparseEvidence(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.NotEmpty(t, report.Readiness.Reasons, "the report does not say what is missing")
	assert.Equal(t, 1, report.Totals.Evaluations)
	assert.Equal(t, 1, report.Totals.Completed)
	assert.Equal(t, 0, report.Totals.Correlated, "an evaluation without an observed request was correlated")
	assert.Equal(t, 1, report.Totals.Uncorrelated)
}

// The comparison is between the suggestion and the route that was actually
// used; the outcomes belong to the route that was used.
func TestShadowReportComparesSuggestionWithActualRoute(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	matched := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	mismatched := shadowFixture(t, "d2", "cc-coding", "mm-fast", at)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{matched, mismatched},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r2", Attempt: 1, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeFailedBeforeFirstToken, ErrorClass: store.ErrorTimeout, DecisionID: "d2", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Comparison.Matched)
	assert.Equal(t, 1, report.Comparison.Mismatched)
	assert.InDelta(t, 0.5, report.Comparison.MatchRate, 0.0001)
	assert.Equal(t, 2, report.Totals.Correlated)
	require.Len(t, report.Mismatches, 1)
	assert.Equal(t, MismatchRouteRejected, report.Mismatches[0].Category)

	// The outcomes are grouped by the route that was actually used.
	require.Len(t, report.ActualRoutes, 2)
	byAlias := map[string]ShadowActualRoute{}
	for _, route := range report.ActualRoutes {
		byAlias[route.Alias] = route
	}
	assert.Equal(t, 1, byAlias["cc-coding"].Attempts)
	assert.Equal(t, 1, byAlias["cc-coding"].Outcomes[string(store.OutcomeSuccess)])
	assert.Equal(t, 1, byAlias["mm-fast"].Outcomes[string(store.OutcomeFailedBeforeFirstToken)])
	assert.Equal(t, 1, byAlias["mm-fast"].ErrorClasses[string(store.ErrorTimeout)])
}

// A request that cannot be tied to an evaluation is uncorrelated, and one that
// used more than one route is ambiguous: neither is counted as a match.
func TestShadowReportExcludesUncorrelatedAndAmbiguous(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	uncorrelated := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	ambiguous := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{uncorrelated, ambiguous},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
			{RequestID: "r1", Attempt: 2, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Uncorrelated)
	assert.Equal(t, 1, report.Totals.Ambiguous)
	assert.Equal(t, 0, report.Comparison.Matched)
	assert.Equal(t, 0, report.Comparison.Mismatched)
	assert.Equal(t, float64(0), report.Comparison.MatchRate)
}

// An unknown observation stays unknown: it is counted as unknown, never as a
// healthy provider and never as zero.
func TestShadowReportCountsUnknownObservations(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	decision := routing.Decision{
		PolicyVersion:      routing.PolicyVersion,
		DecisionID:         "d1",
		SelectedReasonCode: routing.ReasonSelectedByPreference,
		// The payload is the suggestion the record carries, so it names the
		// route the record says was suggested.
		SelectedAlias:    "cc-coding",
		SelectedProvider: "commandcode",
		Candidates: []routing.CandidateEvaluation{{
			Alias:              "cc-coding",
			Provider:           "commandcode",
			QuotaState:         "UNKNOWN",
			QuotaUnknownReason: "STALE_OBSERVATION",
			HealthState:        "UNKNOWN",
			HealthReason:       "NOT_PROBED",
		}}}
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	rec.Payload = string(payload)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Observations.QuotaUnknown)
	assert.Equal(t, 0, report.Observations.QuotaKnown)
	assert.Equal(t, 1, report.Observations.StaleQuota)
	assert.Equal(t, 1, report.Observations.HealthUnknown)
	assert.Equal(t, 1, report.Observations.QuotaUnknownReasons["STALE_OBSERVATION"])
}

// With enough evidence and no failures the report says the evidence is
// sufficient for an operator to review — nothing more.
func TestShadowReportReadinessPassesWithSufficientEvidence(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	// The writer has been running since before the window opened, so its
	// counters cover the whole window.
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: first.Add(-2 * time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessPASS, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	assert.Empty(t, report.Readiness.Reasons)
	assert.InDelta(t, 7200, report.Window.ObservationSpanSeconds, 1)
}

// A window that asks for a day but holds ten minutes of evaluations holds ten
// minutes of evidence: the requested window is not the observation span.
func TestShadowReportThinWindowIsInsufficientData(t *testing.T) {
	first := time.Now().UTC().Add(-30 * time.Minute)
	last := first.Add(10 * time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", last),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: last},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-24 * time.Hour),
		Until: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	assert.InDelta(t, 600, report.Window.ObservationSpanSeconds, 1, "the report measured the requested window, not the evidence")
	assert.Equal(t, 2, report.Totals.Correlated, "the evidence was not correlated")
}

// An evaluation whose observed attempts used more than one route is ambiguous:
// its attempts are excluded from the outcome summaries too, because the route
// that was actually used cannot be named.
func TestShadowReportExcludesAmbiguousAttemptsFromActualRoutes(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r1", Attempt: 2, Provider: "minimax", Model: "mm-fast", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Ambiguous)
	assert.Equal(t, 0, report.Totals.Correlated)
	assert.Empty(t, report.ActualRoutes, "an ambiguous evaluation contributed its attempts to the route summaries")
}

// The attempts of one decision that used the same route are aggregated: the
// route is named, so its outcomes belong to it.
func TestShadowReportAggregatesAttemptsOfOneRoute(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r1", Attempt: 2, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomePartialStream, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r1", Attempt: 3, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Correlated)
	require.Len(t, report.ActualRoutes, 1)
	assert.Equal(t, "cc-coding", report.ActualRoutes[0].Alias)
	assert.Equal(t, 3, report.ActualRoutes[0].Attempts)
	assert.Equal(t, 2, report.ActualRoutes[0].Outcomes[string(store.OutcomeSuccess)])
}

// The same alias served by two providers is two routes: the route that was
// actually used cannot be named.
func TestShadowReportClassifiesAttemptsOfDifferentProvidersAsAmbiguous(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r1", Attempt: 2, Provider: "minimax", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Ambiguous)
	assert.Empty(t, report.ActualRoutes, "an ambiguous evaluation contributed its attempts to the route summaries")
}

// An unrelated request must not crowd out the events of the decision the
// report is about: the events are read by decision id.
func TestShadowReportFindsTheRelevantEventsAmongManyUnrelated(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	usage := make([]store.UsageRecord, 0, 1201)
	for i := range 1200 {
		usage = append(usage, store.UsageRecord{
			RequestID:  fmt.Sprintf("other-%d", i),
			Attempt:    1,
			Provider:   "minimax",
			Model:      "mm-fast",
			Outcome:    store.OutcomeSuccess,
			DecisionID: fmt.Sprintf("other-decision-%d", i),
			ObservedAt: at.Add(time.Duration(i) * time.Second),
		})
	}
	usage = append(usage, store.UsageRecord{
		RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding",
		Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at,
	})
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage:   usage,
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Correlated, "the relevant events were crowded out by unrelated ones")
	assert.Equal(t, 0, report.Totals.Uncorrelated)
	assert.False(t, report.Window.UsageTruncated)
}

// A read that ran into the row cap says so: the evidence is incomplete and
// the report must not present it as complete.
func TestShadowReportMarksTruncatedEvents(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	usage := make([]store.UsageRecord, 0, store.MaxUsageQueryLimit+1)
	for i := range store.MaxUsageQueryLimit + 1 {
		usage = append(usage, store.UsageRecord{
			RequestID: "r1", Attempt: i + 1, Provider: "commandcode", Model: "cc-coding",
			Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at,
		})
	}
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage:   usage,
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.True(t, report.Window.UsageTruncated, "the report did not say that the events were truncated")
	assert.Equal(t, 1, report.Window.UsageTruncatedDecisions)
	assert.Equal(t, 1, report.Totals.Ambiguous, "a decision with missing attempts was compared as if it were complete")
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status)
}

// A window without a completed evaluation cannot pass: there is no evidence.
func TestShadowReportCannotPassWithoutEvaluations(t *testing.T) {
	svc := NewShadowReportService(shadowConfig(), &fakeShadowStore{}, &fakeShadowStore{})

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.Equal(t, 0, report.Totals.Evaluations)
}

// A window that mixes configurations is visible: the fingerprints are named
// instead of being blended into one conclusion.
func TestShadowReportShowsMixedFingerprints(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	first := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	first.ConfigFingerprint = "fingerprint-a"
	second := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	second.ConfigFingerprint = "fingerprint-b"
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{first, second}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"fingerprint-a", "fingerprint-b"}, report.Policy.ConfigFingerprints)
}

// fakeWriterState reports what a shadow writer did.
type fakeWriterState struct {
	dropped int64
	failed  int64
	// pending is how many evaluations are accepted but not written yet.
	pending int64
	// oldest and newest are when the outstanding evaluations were accepted.
	oldest time.Time
	newest time.Time
	// started is when the writer began counting. The zero time means the
	// writer covered everything: it never says when it started.
	started time.Time
}

func (f fakeWriterState) ShadowWriterState() ShadowWriterState {
	return ShadowWriterState{
		QueueCapacity:   shadowQueueCapacity,
		Dropped:         f.dropped,
		Failed:          f.failed,
		Pending:         f.pending,
		OldestPendingAt: f.oldest,
		NewestPendingAt: f.newest,
		Scope:           "process",
		StartedAt:       f.started,
	}
}

// An evaluation the writer could not store is a hole in the evidence: the
// report says how many there are and refuses to call the evidence sufficient.
func TestShadowReportShowsDroppedEvaluations(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)}}
	svc := NewShadowReportService(shadowConfig(), fake, fake).WithWriterStats(fakeWriterState{dropped: 3})

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), report.Writer.Dropped)
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status)
}

// A write the store refused is a hole in the evidence, just like a dropped
// one: the report says how many there are and refuses to call the evidence
// sufficient.
func TestShadowReportFailsCompletenessOnFailedWrites(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake).WithWriterStats(fakeWriterState{failed: 1})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Writer.Failed)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met)
	assert.Contains(t, completeness.Observed, "1 evaluations failed", "the gate does not report the failed writes")
	// The counters of the writer are process-local: the gate has to say so,
	// or a reader takes the count for the count of the window.
	assert.Contains(t, completeness.Observed, "since the writer started",
		"the gate does not say that the counters cover the whole process")
}

// An evaluation that is accepted but not written yet is not in the evidence:
// a report that certified the window while it was still on its way to the
// store would certify a window it has not read.
func TestShadowReportFailsCompletenessWhileAnEvaluationIsNotWrittenYet(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake).WithWriterStats(fakeWriterState{pending: 1})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Writer.Pending)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met)
	assert.Contains(t, completeness.Observed, "1 evaluations are still waiting", "the gate does not report the evaluations that are not written yet")
}

// The evaluation is timestamped by the writer, after it was registered: the
// report certifies a window, and an evaluation that belongs to the window has
// to be countable either in the store or in the pending counter.
func TestShadowWriterStampsTheEvaluationItAccepts(t *testing.T) {
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
	w := newShadowWriter(dec, 4)
	before := time.Now().UTC().Truncate(time.Second)
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
	w.close()

	records := dec.shadow()
	require.Len(t, records, 1, "the evaluation was not written")
	assert.False(t, records[0].CreatedAt.IsZero(), "the evaluation was not timestamped")
	assert.False(t, records[0].CreatedAt.Before(before),
		"the evaluation was timestamped before the writer accepted it")
}

// The timestamp of an evaluation and its registration are one step.
//
// The report closes its window before it reads anything, and the writer stamps
// an evaluation when it accepts it. An evaluation that is stamped inside the
// window but registered after the report read the writer state would belong to
// the window and would be in neither the store nor the outstanding list, so the
// report would certify a window with a hole in it. The stamp is taken under the
// lock the registration takes, so the two cannot come apart.
//
// The test decides when the stamp is taken: the clock of the writer is replaced
// by one that waits, so the test sees the stamp in the middle of the
// registration and can read the state while the registration holds its lock.
func TestShadowWriterStampsTheEvaluationWhenItRegistersIt(t *testing.T) {
	w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
	rec := store.ShadowDecisionRecord{ShadowID: "shadow-1"}

	stamping := make(chan struct{})
	allow := make(chan struct{})
	var allowOnce sync.Once
	release := func() { allowOnce.Do(func() { close(allow) }) }
	// The test releases the stamp even when it fails, so the goroutine that
	// waits for it does not stay behind.
	t.Cleanup(release)
	var stampOnce sync.Once
	w.stamp = func() time.Time {
		stampOnce.Do(func() { close(stamping) })
		<-allow
		return time.Now().UTC()
	}
	registered := make(chan struct{})
	go func() {
		w.markPending(&rec)
		close(registered)
	}()
	awaitSignal(t, stamping, "the writer to stamp the evaluation")

	// The stamp is taken under the lock the registration takes: the lock is
	// held while the stamp is due.
	if w.pendMu.TryLock() {
		w.pendMu.Unlock()
		t.Fatal("the evaluation was stamped outside the registration step")
	}
	select {
	case <-registered:
		t.Fatal("the evaluation was registered before it was stamped")
	default:
	}

	release()
	awaitSignal(t, registered, "the evaluation to be registered")
	assert.Len(t, w.pendingTimes, 1, "the evaluation was not registered")
	assert.Equal(t, rec.CreatedAt, w.state().OldestPendingAt,
		"the state does not report the stamp of the registered evaluation")
}

// The writer counts the evaluations it has not written yet, so the report can
// refuse to certify a window that one of them belongs to.
func TestShadowWriterCountsTheEvaluationsThatAreNotWrittenYet(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 4)
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)

	state := w.state()
	assert.Equal(t, int64(1), state.Pending, "the outstanding evaluation was not counted")
	assert.False(t, state.OldestPendingAt.IsZero(), "the outstanding evaluation has no timestamp")

	close(release)
	require.Eventually(t, func() bool { return w.state().Pending == 0 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was still outstanding after the write")
	state = w.state()
	assert.Equal(t, int64(1), state.Stored)
	assert.True(t, state.OldestPendingAt.IsZero(),
		"the written evaluation kept its timestamp in the outstanding list")
	w.close()
}

// The timestamp of an evaluation and its registration are one step: a report
// that reads the writer state sees the evaluation with the timestamp it
// carries, or does not see it at all. A timestamp taken before the
// registration could fall into a window the report already closed.
func TestShadowWriterRegistersTheEvaluationWithItsTimestamp(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 4)
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseWrite()
		w.close()
	})

	before := time.Now().UTC()
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
	state := w.state()
	require.Equal(t, int64(1), state.Pending)
	require.False(t, state.OldestPendingAt.IsZero(), "the outstanding evaluation has no timestamp")
	assert.False(t, state.OldestPendingAt.Before(before),
		"the outstanding evaluation was stamped before the writer accepted it")

	releaseWrite()
	require.Eventually(t, func() bool { return w.state().Pending == 0 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was still outstanding after the write")
	records := dec.shadow()
	require.Len(t, records, 1)
	assert.Equal(t, state.OldestPendingAt, records[0].CreatedAt,
		"the report saw another timestamp than the one the evaluation carries")
	assert.True(t, w.state().OldestPendingAt.IsZero(), "nothing is outstanding, and the state says so")
}

// The bounds of the outstanding evaluations are the real bounds of their
// stamps, not the order the stamps were taken in: the wall clock can go
// backwards, so the head of the outstanding list is not necessarily the
// oldest evaluation and its tail is not necessarily the newest one.
func TestShadowWriterReportsTheRealBoundsOfTheOutstandingEvaluations(t *testing.T) {
	w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
	oldest := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	newest := oldest.Add(2 * time.Minute)
	// The middle stamp is the one the clock went backwards for: it was taken
	// after the newer one.
	middle := newest.Add(-time.Minute)

	w.pendMu.Lock()
	w.pendingTimes = []time.Time{newest, middle, oldest}
	w.pendMu.Unlock()

	state := w.state()
	assert.Equal(t, oldest, state.OldestPendingAt, "the writer reported a stamp that is not the oldest one")
	assert.Equal(t, newest, state.NewestPendingAt, "the writer reported a stamp that is not the newest one")
}

// A snapshot of the writer must account for every evaluation it accepted: an
// evaluation that is neither outstanding nor counted was lost, and a report
// that read such a snapshot would certify a window with a hole in it.
//
// The transition out of the outstanding list and the counter that accounts for
// it happen in one step, and the snapshot is taken under the same lock, so the
// count holds for every snapshot the reader takes, including the ones taken
// while the writer is settling an evaluation.
func TestShadowWriterStateAccountsForEveryEvaluation(t *testing.T) {
	const evaluations = 50

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "written"},
		{name: "failed", err: errors.New("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &gatedShadowRecorder{gates: make(chan chan struct{}), err: tc.err}
			w := newShadowWriter(rec, evaluations)
			for i := range evaluations {
				w.enqueue(store.ShadowDecisionRecord{ShadowID: fmt.Sprintf("shadow-%d", i)}, nil)
			}
			// Every evaluation is outstanding until the store lets it through.
			require.Equal(t, int64(evaluations), w.state().Pending, "an evaluation was not outstanding")

			// The store holds every write until the test lets it through, so
			// the test decides when the writer settles an evaluation and reads
			// the state after every step instead of racing the worker.
			gate := awaitSignal(t, rec.gates, "the writer to take an evaluation")
			for k := 1; k <= evaluations; k++ {
				// The evaluation is still outstanding while the store holds it.
				state := w.state()
				assert.Equal(t, int64(evaluations), state.Pending+state.Stored+state.Failed+state.Dropped,
					"a snapshot of the writer lost an evaluation")
				assert.Equal(t, int64(evaluations-k+1), state.Pending,
					"an evaluation was settled before the store let it through")
				close(gate)
				if k == evaluations {
					break
				}
				// The next write starts when the previous one was settled.
				gate = awaitSignal(t, rec.gates, "the writer to take the next evaluation")
				state = w.state()
				assert.Equal(t, int64(evaluations), state.Pending+state.Stored+state.Failed+state.Dropped,
					"a snapshot of the writer lost an evaluation")
				assert.Equal(t, int64(evaluations-k), state.Pending,
					"a settled evaluation stayed outstanding")
				assert.Equal(t, int64(k), state.Stored+state.Failed,
					"a settled evaluation was neither written nor failed")
			}
			w.close()

			state := w.state()
			assert.Equal(t, int64(0), state.Pending, "an evaluation stayed outstanding")
			assert.Equal(t, int64(evaluations), state.Stored+state.Failed+state.Dropped,
				"an evaluation was neither written, failed nor dropped")
		})
	}
}

// The transition of an evaluation out of the outstanding list and into the
// counter that accounts for it is one step, and a snapshot of the writer
// taken while the transition is held has to wait for it: the evaluation is
// accounted for exactly once, either as outstanding before the step or as
// stored after it, never as neither and never as both.
func TestShadowWriterSettlesAnEvaluationInOneStep(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
	// The hook holds the transition where the test can watch it.
	w.settleHook = func() {
		enteredOnce.Do(func() { close(entered) })
		<-release
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		w.close()
	})

	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer did not settle the evaluation")
	}

	// The snapshot is taken while the transition is held. It has to wait for
	// the transition to finish.
	snapshots := make(chan ShadowWriterState, 1)
	go func() { snapshots <- w.state() }()
	select {
	case state := <-snapshots:
		t.Fatalf("the state was read while the accounting transition was held: %+v", state)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case state := <-snapshots:
		assert.Equal(t, int64(0), state.Pending, "the settled evaluation stayed outstanding")
		assert.Equal(t, int64(1), state.Stored, "the settled evaluation was not counted as written")
		assert.Equal(t, int64(1), state.Pending+state.Stored+state.Failed+state.Dropped,
			"the snapshot does not account for the evaluation exactly once")
	case <-time.After(5 * time.Second):
		t.Fatal("the state was not read after the transition")
	}

	// Every later snapshot accounts for the evaluation once as well: it is
	// neither outstanding nor counted twice.
	state := w.state()
	assert.Equal(t, int64(0), state.Pending, "the settled evaluation stayed outstanding")
	assert.Equal(t, int64(1), state.Pending+state.Stored+state.Failed+state.Dropped,
		"the snapshot does not account for the evaluation exactly once")
}

// gatedShadowRecorder holds every write until the test lets it through, so a
// test decides when the writer settles an evaluation.
type gatedShadowRecorder struct {
	gates chan chan struct{}
	err   error
}

func (g *gatedShadowRecorder) SaveShadowDecision(ctx context.Context, _ store.ShadowDecisionRecord) error {
	gate := make(chan struct{})
	select {
	case g.gates <- gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return g.err
}

// writerStats reports the state of a writer the test drives by hand.
type writerStats struct {
	w *shadowWriter
}

func (s writerStats) ShadowWriterState() ShadowWriterState {
	return s.w.state()
}

// racingStore lets the test accept an evaluation while the report reads the
// store, so the race between the two is decided by the test and not by luck.
type racingStore struct {
	*fakeShadowStore
	accept func()
}

func (s racingStore) ShadowDecisions(ctx context.Context, since, until time.Time, limit int) ([]store.ShadowDecisionRecord, error) {
	if s.accept != nil {
		s.accept()
	}
	return s.fakeShadowStore.ShadowDecisions(ctx, since, until, limit)
}

// An evaluation that belongs to the window and is still on its way to the
// store is not in the evidence yet: a report that certified the window while
// it was outstanding would certify a window it has not read.
func TestShadowReportRefusesToCertifyAnEvaluationThatIsStillBeingWritten(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 4)
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseWrite()
		w.close()
	})
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
	require.Eventually(t, func() bool { return w.state().Pending == 1 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was not accepted")

	reader := &fakeShadowStore{}
	svc := NewShadowReportService(shadowConfig(), reader, reader).WithWriterStats(writerStats{w})
	// The window opens when the writer started, so the writer covers it and
	// the only thing that can hold the window back is the evaluation that is
	// still on its way to the store.
	window := ShadowReportRequest{Since: w.started}

	report, err := svc.Report(context.Background(), window)
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Writer.Pending)
	completeness := gateByName(t, report, "evidence_completeness")
	assert.False(t, completeness.Met, "a window with an evaluation still on its way to the store was certified")
	assert.Contains(t, completeness.Observed, "one of them belongs to the window",
		"the gate does not say that the outstanding evaluation belongs to the window")

	// The evaluation is written: the window is complete now.
	releaseWrite()
	require.Eventually(t, func() bool { return w.state().Pending == 0 }, 5*time.Second, 10*time.Millisecond,
		"the evaluation was still outstanding after the write")
	report, err = svc.Report(context.Background(), window)
	require.NoError(t, err)
	completeness = gateByName(t, report, "evidence_completeness")
	assert.True(t, completeness.Met, "a written evaluation kept the window from being certified: %s", completeness.Observed)
}

// An evaluation accepted while the report reads the store was accepted after
// the window closed: it belongs to a later window, so it neither belongs to
// the evidence of this one nor keeps it from being certified.
func TestShadowReportIgnoresAnEvaluationAcceptedWhileItReadsTheStore(t *testing.T) {
	release := make(chan struct{})
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: release}
	w := newShadowWriter(dec, 4)
	t.Cleanup(func() {
		close(release)
		w.close()
	})

	reader := &racingStore{fakeShadowStore: &fakeShadowStore{}}
	reader.accept = func() {
		w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
	}
	svc := NewShadowReportService(shadowConfig(), reader, reader).WithWriterStats(writerStats{w})

	report, err := svc.Report(context.Background(), ShadowReportRequest{Since: w.started})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Window.EvaluationsRead, "an evaluation of a later window was read as evidence")
	completeness := gateByName(t, report, "evidence_completeness")
	assert.True(t, completeness.Met, "an evaluation of a later window kept the window from being certified: %s", completeness.Observed)
	assert.Contains(t, completeness.Observed, "no evaluation is waiting to be written",
		"the gate does not report that nothing was outstanding when the window closed")
}

// An evaluation that is still on its way to the store but was accepted before
// the window opened belongs to an earlier window: it neither is evidence of
// this one nor keeps it from being certified.
func TestShadowReportIgnoresAnEvaluationAcceptedBeforeTheWindowOpened(t *testing.T) {
	accepted := time.Now().UTC().Add(-3 * time.Hour)
	reader := &fakeShadowStore{}
	svc := NewShadowReportService(shadowConfig(), reader, reader).WithWriterStats(fakeWriterState{
		pending: 1,
		oldest:  accepted,
		newest:  accepted,
		started: accepted.Add(-time.Hour),
	})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: accepted.Add(time.Hour),
		Until: accepted.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	completeness := gateByName(t, report, "evidence_completeness")
	assert.True(t, completeness.Met,
		"an evaluation of an earlier window kept the window from being certified: %s", completeness.Observed)
	assert.Contains(t, completeness.Observed, "accepted before the window opened",
		"the gate does not say that the outstanding evaluation belongs to an earlier window")
}

// gateByName returns the gate the report shows under the given name.
func gateByName(t *testing.T, report ShadowReport, name string) *ShadowGate {
	t.Helper()
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == name {
			return &report.Readiness.Gates[i]
		}
	}
	t.Fatalf("the report has no %s gate", name)
	return nil
}

// The same alias served by another provider is another route: the suggestion
// and the route that was used are not the same, so the evaluation is a
// mismatch and not a match.
func TestShadowReportDoesNotMatchTheSameAliasOnAnotherProvider(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "minimax", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Comparison.Matched, "a different provider behind the same alias was counted as a match")
	assert.Equal(t, 1, report.Comparison.Mismatched)
	assert.Equal(t, 1, report.Totals.Correlated)
	require.Len(t, report.Mismatches, 1)
	assert.Equal(t, "minimax", report.Mismatches[0].ActualProvider)
}

// Two providers serving the same alias are two routes: the report keeps their
// attempts apart instead of merging them into one summary.
func TestShadowReportKeepsProvidersOfOneAliasApart(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", at),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", at),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r2", Attempt: 1, Provider: "minimax", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	require.Len(t, report.ActualRoutes, 2, "the attempts of two providers were merged into one route")
	attempts := map[string]int{}
	for _, route := range report.ActualRoutes {
		assert.Equal(t, "cc-coding", route.Alias)
		attempts[route.Provider] = route.Attempts
	}
	assert.Equal(t, map[string]int{"commandcode": 1, "minimax": 1}, attempts)
}

// The report runs out of event budget: the decisions it never queried are
// ambiguous, not uncorrelated. It did not establish that their requests had
// no observed attempts; it stopped reading.
func TestShadowReportMarksUnreadDecisionsAmbiguous(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	decisions := 400
	records := make([]store.ShadowDecisionRecord, 0, decisions)
	usage := make([]store.UsageRecord, 0, decisions*19)
	for i := range decisions {
		id := fmt.Sprintf("d%d", i)
		records = append(records, shadowFixture(t, id, "cc-coding", "cc-coding", at))
		if i >= shadowReportUsageBatchSize*6 {
			// The decisions the report never reaches: their attempts are
			// never read.
			continue
		}
		for attempt := range 19 {
			usage = append(usage, store.UsageRecord{
				RequestID: fmt.Sprintf("r%d", i), Attempt: attempt + 1, Provider: "commandcode", Model: "cc-coding",
				Outcome: store.OutcomeSuccess, DecisionID: id, ObservedAt: at,
			})
		}
	}
	fake := &fakeShadowStore{records: records, usage: usage}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.True(t, report.Window.UsageTruncated, "the report did not say that it ran out of event budget")
	unread := decisions - shadowReportUsageBatchSize*6
	assert.Equal(t, unread, report.Totals.Ambiguous, "the decisions that were never read are not ambiguous")
	assert.Equal(t, 0, report.Totals.Uncorrelated, "the decisions that were never read are reported as uncorrelated")
	assert.NotEqual(t, ShadowReadinessPASS, report.Readiness.Status)
}

// An evaluation the policy did not reproduce fails the report: the evidence
// does not describe the deployed policy.
func TestShadowReportFailsWhenThePolicyDoesNotReproduce(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	rec := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	rec.LiveAlias = "mm-fast"
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{rec}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{Since: at.Add(-2 * time.Hour), Until: at.Add(time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessFAIL, report.Readiness.Status)
}

// A report over a window in which the shadow evaluation does not run still
// shows the evidence that was collected: the mode is reported, not the evidence
// hidden.
func TestShadowReportKeepsEvidenceWhenShadowIsDisabled(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)}}
	cfg := shadowConfig()
	cfg.Routing.Mode = settings.RoutingModeActive
	svc := NewShadowReportService(cfg, fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.False(t, report.Policy.ShadowEnabled)
	assert.Equal(t, string(settings.RoutingModeActive), report.Policy.RoutingMode)
	assert.Equal(t, 1, report.Totals.Evaluations, "the evidence of a disabled window was hidden")
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.NotContains(t, report.Readiness.Summary, "the routing mode is not shadow")
}

// A window without any evaluation and with the shadow evaluation not running
// says why it holds no evidence.
func TestShadowReportExplainsAnEmptyDisabledWindow(t *testing.T) {
	cfg := shadowConfig()
	cfg.Routing.Mode = settings.RoutingModeActive
	svc := NewShadowReportService(cfg, &fakeShadowStore{}, &fakeShadowStore{})

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Totals.Evaluations)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.Contains(t, report.Readiness.Summary, "the routing mode is not shadow")
}

// The writer counters are process-local: a window that opens before the
// writer started holds evaluations this process never saw, and their
// completeness cannot be established. The report says so instead of passing.
func TestShadowReportFailsCompletenessWhenTheWindowPredatesTheWriter(t *testing.T) {
	first := time.Now().UTC().Add(-3 * time.Hour)
	second := first.Add(2 * time.Hour)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{
			shadowFixture(t, "d1", "cc-coding", "cc-coding", first),
			shadowFixture(t, "d2", "cc-coding", "cc-coding", second),
		},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: first},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: second},
		},
	}
	// The writer started two hours into the window: the first evaluation was
	// written by an earlier process.
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: first.Add(time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: first.Add(-time.Hour),
		Until: second.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met)
	assert.Contains(t, completeness.Observed, "before the writer started", "the gate does not explain the missing coverage")
}

// A window that ends after the report was produced asks about evaluations
// that have not happened yet: the writer counters cannot speak about them, so
// the evidence of such a window is not certified complete.
func TestShadowReportFailsCompletenessWhenTheWindowEndsInTheFuture(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: at.Add(-time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: at.Add(-time.Hour),
		Until: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met)
	assert.Contains(t, completeness.Observed, "ends after the report was produced", "the gate does not explain the missing coverage")
}

// A window with more evaluations than the report may read is truncated: the
// report analyses the newest ones and says that the rest were left unread.
func TestShadowReportMarksTruncatedEvaluations(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	records := make([]store.ShadowDecisionRecord, 0, shadowReportMaxRecords+10)
	for i := range shadowReportMaxRecords + 10 {
		records = append(records, shadowFixture(t, fmt.Sprintf("d%d", i), "cc-coding", "cc-coding", at))
	}
	fake := &fakeShadowStore{records: records}
	svc := NewShadowReportService(shadowConfig(), fake, fake).
		WithWriterStats(fakeWriterState{started: at.Add(-time.Hour)})

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.True(t, report.Window.EvaluationsTruncated, "the report did not say that it left evaluations unread")
	assert.Equal(t, shadowReportMaxRecords, report.Window.EvaluationsRead)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	var completeness *ShadowGate
	for i := range report.Readiness.Gates {
		if report.Readiness.Gates[i].Name == "evidence_completeness" {
			completeness = &report.Readiness.Gates[i]
		}
	}
	require.NotNil(t, completeness, "the report has no evidence completeness gate")
	assert.False(t, completeness.Met)
	assert.Contains(t, completeness.Observed, "more evaluations than", "the gate does not report the unread evaluations")
}

// The worker must not start while the writer is closing: the wait for it and
// its start are ordered by the same lock.
func TestShadowWriterCloseRacesTheFirstEnqueue(t *testing.T) {
	for range 200 {
		w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)
		}()
		go func() {
			defer wg.Done()
			w.close()
		}()
		wg.Wait()
	}
}

// An evaluation that arrives after the writer has closed starts no worker and
// is counted as dropped: the shutdown must not be undone by a late arrival.
func TestShadowWriterEnqueueAfterCloseStartsNoWorker(t *testing.T) {
	for range 200 {
		rec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
		w := newShadowWriter(rec, 4)
		w.close()
		w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, nil)

		state := w.state()
		assert.Equal(t, int64(1), state.Dropped, "the late evaluation was not counted as dropped")
		assert.Equal(t, int64(0), state.Stored, "the late evaluation was written after the shutdown")
		assert.Empty(t, rec.shadow(), "the late evaluation reached the store")
	}
}

// The warning about a drop must not be written on the caller's goroutine at
// all: a logger that blocks would hold the request that lost its evaluation,
// and the request is over by the time the message is due.
func TestShadowWriterReportsADropOffTheCallerGoroutine(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLog := func() { releaseOnce.Do(func() { close(release) }) }
	log := slog.New(&blockingLogHandler{entered: entered, release: release})

	started := make(chan struct{})
	rec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: make(chan struct{}), started: started}
	w := newShadowWriter(rec, 1)
	t.Cleanup(func() {
		// The store is released first: the drain has to finish before the
		// reporter is told to stop.
		close(rec.release)
		releaseLog()
		w.close()
	})

	// The worker holds the first evaluation, so the queue is full from the
	// second one on and the third is dropped.
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, log)
	awaitSignal(t, started, "the worker to take the evaluation")
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-2"}, log)

	done := make(chan struct{})
	go func() {
		w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-3"}, log)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		releaseLog()
		t.Fatal("the drop was reported on the caller's goroutine: a blocked logger held the request")
	}
	// The message itself does reach the logger, on the goroutine of the
	// messages.
	awaitSignal(t, entered, "the warning about the drop to reach the logger")
	releaseLog()
}

// A logger that blocks must not hold up the drain: the queue has to empty, and
// the shutdown waits for it.
func TestShadowWriterDrainsWhileALoggerBlocks(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLog := func() { releaseOnce.Do(func() { close(release) }) }
	log := slog.New(&blockingLogHandler{entered: entered, release: release})

	// Every write is refused, so the drain produces one message per
	// evaluation and the first of them blocks in the logger.
	rec := &failingShadowRecorder{attempted: make(chan struct{}, 8)}
	w := newShadowWriter(rec, 8)
	t.Cleanup(func() {
		releaseLog()
		w.close()
	})

	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, log)
	awaitSignal(t, entered, "the warning about the failed write to reach the logger")

	// The queue drains while the logger holds the first message: three more
	// evaluations are accepted and written, and none of them waits for it.
	for i := range 3 {
		w.enqueue(store.ShadowDecisionRecord{ShadowID: fmt.Sprintf("shadow-%d", i+2)}, log)
	}
	for range 4 {
		awaitSignal(t, rec.attempted, "a write while the logger is blocked")
	}
	releaseLog()
}

// A drop that is counted just before a shutdown still reaches the log: the
// message is handed over under the lock that the shutdown takes, so a close
// cannot slip between the count and the warning.
func TestShadowWriterKeepsTheDropMessageAcrossAShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLog := func() { releaseOnce.Do(func() { close(release) }) }
	log := slog.New(&blockingLogHandler{entered: entered, release: release})

	started := make(chan struct{})
	held := make(chan struct{})
	proceed := make(chan struct{})
	rec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: make(chan struct{}), started: started}
	w := newShadowWriter(rec, 1)
	// The drop is held inside the critical section of enqueue, before the
	// message is handed over: exactly the moment a shutdown would have to
	// interleave to lose it.
	var heldOnce sync.Once
	var proceedOnce sync.Once
	releaseProceed := func() { proceedOnce.Do(func() { close(proceed) }) }
	w.dropHook = func() {
		heldOnce.Do(func() { close(held) })
		<-proceed
	}
	var storeOnce sync.Once
	releaseStore := func() { storeOnce.Do(func() { close(rec.release) }) }
	t.Cleanup(func() {
		releaseProceed()
		releaseStore()
		releaseLog()
		w.close()
	})

	// The worker holds the first evaluation, so the queue is full from the
	// second one on and the third is dropped.
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, log)
	awaitSignal(t, started, "the worker to take the evaluation")
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-2"}, log)
	go w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-3"}, log)
	awaitSignal(t, held, "the drop to be counted")

	// The shutdown races the held drop. If the message were handed over
	// after the lock was released, this shutdown would close the channel of
	// the messages first and the warning would be gone for good.
	closed := make(chan struct{})
	go func() {
		releaseStore()
		releaseLog()
		w.close()
		close(closed)
	}()
	// The shutdown is given a chance to reach the lock the drop holds, so
	// the race below is the one the test is about and not an empty one. The
	// message reaching the logger afterwards is the evidence that it did not
	// slip through the shutdown.
	time.Sleep(50 * time.Millisecond)
	releaseProceed()

	awaitSignal(t, entered, "the warning about the drop to reach the logger")
	releaseLog()
	awaitSignal(t, closed, "the shutdown to finish")

	assert.Equal(t, int64(1), w.state().Dropped, "the drop was not counted")
}

// A full queue of messages leaves the next one out instead of holding the
// caller: the counters are the fact and the diagnostic must never become a
// reason to wait.
func TestShadowWriterLeavesOutANoticeThatDoesNotFit(t *testing.T) {
	w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
	// The messages fill the queue: nothing drains it, because no worker was
	// ever started.
	for range shadowNoticeQueue {
		w.notify(shadowNotice{reason: "a message"})
	}
	assert.Len(t, w.notices, shadowNoticeQueue, "the queue did not take the messages that fit")

	done := make(chan struct{})
	go func() {
		w.notify(shadowNotice{reason: "the message that does not fit"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a full queue of messages held the caller: the drop has to be left out")
	}
	assert.Len(t, w.notices, shadowNoticeQueue, "a message that did not fit was counted as queued")
}

// An evaluation that arrives after the shutdown has begun is counted as
// dropped, and the operator is told why: the goroutine of the messages may
// still be draining, so the reason is handed over while the lock is held.
func TestShadowWriterReportsALateDrop(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLog := func() { releaseOnce.Do(func() { close(release) }) }
	log := slog.New(&blockingLogHandler{entered: entered, release: release})

	started := make(chan struct{})
	rec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}, release: make(chan struct{}), started: started}
	w := newShadowWriter(rec, 4)
	var storeOnce sync.Once
	releaseStore := func() { storeOnce.Do(func() { close(rec.release) }) }
	t.Cleanup(func() {
		releaseStore()
		releaseLog()
		w.close()
	})

	// The worker is held in the store, so the drain of the shutdown is still
	// running when the late evaluation arrives: the goroutine of the messages
	// is open, and the reason of the late drop can still reach it.
	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-1"}, log)
	awaitSignal(t, started, "the worker to take the evaluation")
	closed := make(chan struct{})
	go func() {
		w.close()
		close(closed)
	}()
	awaitSignalWithBound(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.closed
	}, "the shutdown to close the writer for new evaluations")

	w.enqueue(store.ShadowDecisionRecord{ShadowID: "shadow-late"}, log)
	awaitSignal(t, entered, "the warning about the late evaluation to reach the logger")
	assert.Equal(t, int64(1), w.state().Dropped, "the late evaluation was not counted as dropped")

	releaseLog()
	releaseStore()
	awaitSignal(t, closed, "the shutdown to finish")
	assert.Equal(t, int64(1), w.state().Stored, "the held evaluation was not written")
}

// A message that arrives after the writer closed goes nowhere, and it must not
// panic on the closed channel of the messages.
func TestShadowWriterDropsANoticeAfterClose(t *testing.T) {
	w := newShadowWriter(&fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}, 4)
	w.close()
	assert.NotPanics(t, func() {
		w.notify(shadowNotice{reason: "a late message"})
	})
}

// failingShadowRecorder refuses every write and reports each attempt, so a
// test can watch the worker go through the queue.
type failingShadowRecorder struct {
	attempted chan struct{}
}

func (f *failingShadowRecorder) SaveShadowDecision(context.Context, store.ShadowDecisionRecord) error {
	select {
	case f.attempted <- struct{}{}:
	default:
	}
	return errors.New("the store refused the evaluation")
}

// blockingLogHandler holds the first record it is given, so a test can see
// what the code around the log does while the log is blocked.
type blockingLogHandler struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *blockingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *blockingLogHandler) Handle(context.Context, slog.Record) error {
	blocked := false
	h.once.Do(func() {
		blocked = true
		close(h.entered)
	})
	if blocked {
		<-h.release
	}
	return nil
}

func (h *blockingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *blockingLogHandler) WithGroup(string) slog.Handler { return h }

// The recommendation distribution counts the decisions that found no eligible
// candidate as their own bucket.
func TestShadowReportCountsNoRouteRecommendations(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	noRoute := shadowFixture(t, "d1", "", "", at)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{noRoute}}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	require.Len(t, report.Recommendations, 1)
	assert.True(t, report.Recommendations[0].NoRoute)
	assert.Equal(t, 1, report.Recommendations[0].Count)
}
