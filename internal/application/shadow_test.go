package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// fakeShadowDecisions is a decision store that also persists shadow
// evaluations, the way the real store does.
type fakeShadowDecisions struct {
	*fakeDecisions
	shadowMu   sync.Mutex
	shadowRecs []store.ShadowDecisionRecord
	shadowErr  error
}

func (f *fakeShadowDecisions) SaveShadowDecision(_ context.Context, r store.ShadowDecisionRecord) error {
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
// shadow evaluations.
func newShadowService(enabled bool) (*RouteService, *fakeShadowDecisions, *fakeAffinity) {
	cfg := testConfig()
	cfg.Shadow = config.Shadow{
		Enabled:                   enabled,
		MinObservationDuration:    time.Hour,
		MinCorrelatedObservations: 2,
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
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()}, state, aff, dec)
	return svc, dec, aff
}

// Shadow mode is off by default: a deployment that never mentions shadow
// behaves exactly as it did before.
func TestShadowDisabledRecordsNothing(t *testing.T) {
	svc, dec, _ := newShadowService(false)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Empty(t, dec.shadow(), "a disabled shadow branch wrote an evaluation")
}

// The shadow branch must not change what the agent is told: the live alias,
// the decision and the affinity lifecycle are the same with shadow on and
// shadow off.
func TestShadowEnabledKeepsLiveRouteIdentical(t *testing.T) {
	off, _, offAff := newShadowService(false)
	on, dec, onAff := newShadowService(true)

	offDecision, err := off.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	onDecision, err := on.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)

	assert.Equal(t, offDecision.SelectedAlias, onDecision.SelectedAlias, "the shadow branch changed the alias")
	assert.Equal(t, offDecision.SelectedProvider, onDecision.SelectedProvider, "the shadow branch changed the provider")
	assert.Equal(t, offDecision.Rejected, onDecision.Rejected, "the shadow branch changed the decision")
	assert.Equal(t, offAff.m["s1"].Alias, onAff.m["s1"].Alias, "the shadow branch changed the session pin")
	assert.Len(t, onAff.m, 1, "the shadow branch wrote a second pin")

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

// A shadow write that fails is a diagnostic, not a routing error.
func TestShadowFailureDoesNotFailLiveRoute(t *testing.T) {
	svc, dec, aff := newShadowService(true)
	dec.shadowErr = errors.New("boom")

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err, "a failed shadow write failed the live route")
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Len(t, aff.m, 1, "the failed shadow write changed the affinity lifecycle")
}

// Without a consistent snapshot there is nothing to suggest: the evaluation is
// recorded as unavailable, with its reason and without a suggestion.
func TestShadowRecordsUnavailableEvaluationWithoutSuggestion(t *testing.T) {
	svc, dec, _ := newShadowService(true)
	svc.state.(*fakeState).pollErr = errors.New("boom")

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err, "the live route succeeded without a state snapshot")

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
	svc, dec, _ := newShadowService(true)

	req := routeReq("s1")
	req.TaskClass = routing.TaskCoding
	req.Preference = &routing.RoutePreference{ModelAlias: "cc-coding"}
	_, err := svc.Route(context.Background(), req)
	require.NoError(t, err)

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
	return out, nil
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
	payload, err := json.Marshal(decision)
	require.NoError(t, err)
	snapshot := at
	return store.ShadowDecisionRecord{
		ShadowID:          "shadow-" + id,
		DecisionID:        id,
		SessionID:         "s1",
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: "fingerprint",
		SuggestedAlias:    suggested,
		SuggestedProvider: "commandcode",
		LiveAlias:         live,
		LiveProvider:      "commandcode",
		ReasonCode:        string(routing.ReasonSelectedByPreference),
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshot,
		Payload:           string(payload),
		CreatedAt:         at,
	}
}

func shadowConfig() config.Config {
	cfg := config.Default()
	cfg.Shadow = config.Shadow{
		Enabled:                   true,
		MinObservationDuration:    time.Hour,
		MinCorrelatedObservations: 2,
	}
	return cfg
}

// A report over a thin window says so: it does not call the evidence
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
	decision := routing.Decision{Candidates: []routing.CandidateEvaluation{{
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
	at := time.Now().UTC().Add(-time.Minute)
	first := shadowFixture(t, "d1", "cc-coding", "cc-coding", at)
	second := shadowFixture(t, "d2", "cc-coding", "cc-coding", at)
	fake := &fakeShadowStore{
		records: []store.ShadowDecisionRecord{first, second},
		usage: []store.UsageRecord{
			{RequestID: "r1", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d1", ObservedAt: at},
			{RequestID: "r2", Attempt: 1, Provider: "commandcode", Model: "cc-coding", Outcome: store.OutcomeSuccess, DecisionID: "d2", ObservedAt: at},
		},
	}
	svc := NewShadowReportService(shadowConfig(), fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{
		Since: at.Add(-2 * time.Hour),
		Until: at.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, ShadowReadinessPASS, report.Readiness.Status, "reasons=%v", report.Readiness.Reasons)
	assert.Empty(t, report.Readiness.Reasons)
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

// A report over a window in which shadow is switched off still shows the
// evidence that was collected: the switch state is reported, not the evidence
// hidden.
func TestShadowReportKeepsEvidenceWhenShadowIsDisabled(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	fake := &fakeShadowStore{records: []store.ShadowDecisionRecord{shadowFixture(t, "d1", "cc-coding", "cc-coding", at)}}
	cfg := shadowConfig()
	cfg.Shadow.Enabled = false
	svc := NewShadowReportService(cfg, fake, fake)

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.False(t, report.Policy.ShadowEnabled)
	assert.Equal(t, 1, report.Totals.Evaluations, "the evidence of a disabled window was hidden")
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.NotContains(t, report.Readiness.Summary, "shadow evaluation is disabled")
}

// A window without any evaluation and with shadow switched off says why it
// holds no evidence.
func TestShadowReportExplainsAnEmptyDisabledWindow(t *testing.T) {
	cfg := shadowConfig()
	cfg.Shadow.Enabled = false
	svc := NewShadowReportService(cfg, &fakeShadowStore{}, &fakeShadowStore{})

	report, err := svc.Report(context.Background(), ShadowReportRequest{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Totals.Evaluations)
	assert.Equal(t, ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.Contains(t, report.Readiness.Summary, "shadow evaluation is disabled")
}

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
