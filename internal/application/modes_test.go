package application

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// The mode is the boundary the operator controls. These tests are the
// deployment-level contract: what each mode does with a request, and what a
// rollback to manual leaves behind.

// modeState is the state both providers are available in.
func modeState() *fakeState {
	return &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
}

// A deployment that never named a mode must not route automatically. This is
// the regression that keeps active mode impossible without an explicit
// opt-in.
func TestDefaultDeploymentDoesNotRouteAutomatically(t *testing.T) {
	cfg := config.Default()
	require.Equal(t, settings.RoutingModeManual, cfg.Routing.Mode, "the default mode is not the safe one")

	cfg.Catalogue.Aliases = map[string]config.Model{
		"cc-coding": {Model: "commandcode/glyph:free", Deployment: "openai/glyph:free"},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1}},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Empty(t, got.SelectedAlias, "a deployment without a mode routed automatically")
	assert.Equal(t, routing.ReasonManualModeNoRoute, got.NoRouteReasonCode)
	assert.Empty(t, aff.m, "a refused request pinned a route")
}

// The refusal is audited like every other decision: the history says why the
// request had no route.
func TestManualModeAuditsTheRefusal(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeManual
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Empty(t, got.SelectedAlias)
	require.Len(t, dec.records, 1)

	rec := dec.records[0]
	assert.Empty(t, rec.SelectedAlias)
	var payload struct {
		RoutingMode     string             `json:"routing_mode"`
		NoRouteReason   string             `json:"no_route_reason"`
		NoRouteReasonID routing.ReasonCode `json:"no_route_reason_code"`
		OverrideApplied bool               `json:"override_applied"`
	}
	require.NoError(t, json.Unmarshal([]byte(rec.Payload), &payload))
	assert.Equal(t, string(settings.RoutingModeManual), payload.RoutingMode, "the decision does not name its mode")
	assert.Equal(t, routing.ReasonManualModeNoRoute, payload.NoRouteReasonID)
	assert.NotEmpty(t, payload.NoRouteReason)
	assert.False(t, payload.OverrideApplied)
}

// Shadow mode routes the policy decision and records the evaluation beside it.
// The evaluation never changes the live alias.
func TestShadowModeRoutesAndRecordsTheEvaluation(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeShadow
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)
	t.Cleanup(svc.Close)
	// The shadow branch is made to disagree with the live decision. Without a
	// difference the two are the same call and the record proves nothing: this
	// is the only way to see that the live route is not taken from the branch
	// and that the record keeps the two apart.
	svc.shadowSelect = func(routing.RouteRequest, routing.SelectState) routing.Decision {
		return routing.Decision{
			DecisionID:         "shadow-only-decision",
			PolicyVersion:      routing.PolicyVersion,
			SelectedAlias:      "mm-fast",
			SelectedProvider:   "minimax",
			SelectedReasonCode: routing.ReasonSelectedByPreference,
		}
	}

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias, "shadow mode did not route the policy decision")
	assert.Equal(t, string(settings.RoutingModeShadow), got.RoutingMode)

	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1)
	assert.Equal(t, "mm-fast", records[0].SuggestedAlias, "the record does not carry the suggestion")
	assert.Equal(t, "cc-coding", records[0].LiveAlias, "the record does not carry the live route")
	assert.Equal(t, got.DecisionID, records[0].DecisionID)
}

// The record of an evaluation that found no route keeps the reason of the
// no-route decision. The reason is persisted beside the payload, so the
// report can tell a record that says why it found no route from a record
// that lost the reason.
func TestShadowModeRecordsTheReasonOfANoRouteEvaluation(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeShadow
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)
	t.Cleanup(svc.Close)
	svc.shadowSelect = func(routing.RouteRequest, routing.SelectState) routing.Decision {
		return routing.Decision{
			DecisionID:        "shadow-only-decision",
			PolicyVersion:     routing.PolicyVersion,
			NoRouteReasonCode: routing.ReasonNoEligibleCandidate,
			NoRouteReason:     "no candidate was eligible",
		}
	}

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	svc.Close()
	records := dec.shadow()
	require.Len(t, records, 1)
	assert.Equal(t, string(routing.ReasonNoEligibleCandidate), records[0].ReasonCode,
		"the record does not carry the reason of the no-route evaluation")
	assert.Equal(t, "no candidate was eligible", records[0].Reason,
		"the record does not carry the prose of the no-route evaluation")
}

// Active mode routes the policy decision and records no evaluation.
func TestActiveModeRoutesWithoutAnEvaluation(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeActive
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeShadowDecisions{fakeDecisions: &fakeDecisions{}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)
	t.Cleanup(svc.Close)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.Equal(t, string(settings.RoutingModeActive), got.RoutingMode)

	svc.Close()
	assert.Empty(t, dec.shadow(), "active mode recorded a shadow evaluation")
}

// Manual mode routes the explicit route the request names and pins it.
func TestManualModeRoutesTheExplicitOverride(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeManual
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, modeState(), aff, dec)

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{Provider: "minimax", ModelAlias: "mm-fast"}
	got, err := svc.Route(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "mm-fast", got.SelectedAlias)
	assert.True(t, got.OverrideApplied)
	assert.Equal(t, "mm-fast", aff.m["s1"].Alias)
}

// Both providers unavailable: the request has no route, and the decision says
// so with the stable code. No third party and no hidden fallback.
func TestNoRouteWhenBothProvidersAreUnavailable(t *testing.T) {
	cfg := testConfig()
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaExhausted, 0), quotaSnap("minimax", store.QuotaExhausted, 0)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Empty(t, got.SelectedAlias)
	assert.Equal(t, routing.ReasonNoEligibleCandidate, got.NoRouteReasonCode)
	assert.Empty(t, aff.m, "a request without a route pinned a route")
}

// A provider that reports itself unavailable is not routable, whatever its
// quota says. Both providers down is a different situation from both
// exhausted, and it has to be refused on its own evidence.
func TestNoRouteWhenBothProvidersAreHealthUnavailable(t *testing.T) {
	cfg := testConfig()
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Unavailable), healthRec("minimax", store.Unavailable)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Empty(t, got.SelectedAlias, "an unavailable provider was routed to")
	assert.Equal(t, routing.ReasonNoEligibleCandidate, got.NoRouteReasonCode)
	assert.Empty(t, aff.m, "a request without a route pinned a route")
}

// Rollback is a mode change, not a data change: the decisions, the quota
// history and the session leases stay, and the controller stops routing
// automatically.
func TestRollbackToManualPreservesHistoryAndStopsRouting(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeActive
	state := modeState()
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	active := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	got, err := active.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Equal(t, "cc-coding", got.SelectedAlias)
	require.Len(t, dec.records, 1)

	// The rollback: the same deployment, the same stores, manual mode.
	cfg.Routing.Mode = settings.RoutingModeManual
	rolled := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	after, err := rolled.Route(context.Background(), routeReq("s2"))
	require.NoError(t, err)
	assert.Empty(t, after.SelectedAlias, "the rollback did not stop the automatic routing")
	assert.Equal(t, routing.ReasonManualModeNoRoute, after.NoRouteReasonCode)

	// Nothing was deleted by the rollback.
	assert.Len(t, dec.records, 2, "the rollback dropped a decision")
	assert.NotEmpty(t, aff.m["s1"], "the rollback dropped the session lease")
	assert.Equal(t, "cc-coding", aff.m["s1"].Alias, "the rollback moved the session")
}

// The quota history lives in the database, and the rollback must leave it
// there: it is the evidence an operator needs to decide whether to roll
// forward again. This runs against the real store, because a fake cannot show
// that the rows are still in SQLite.
func TestRollbackToManualKeepsTheQuotaHistory(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	now := time.Now().UTC()
	require.NoError(t, st.SavePollResult(ctx, store.PollResult{
		Provider:    "commandcode",
		Snapshot:    quotaSnap("commandcode", store.QuotaAvailable, 80),
		Health:      healthRec("commandcode", store.Healthy),
		AttemptedAt: now,
		SuccessAt:   &now,
	}))

	cfg := testConfig()
	cfg.Routing.Mode = settings.RoutingModeActive
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	active := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, st, aff, dec)

	got, err := active.Route(ctx, routeReq("s1"))
	require.NoError(t, err)
	require.Equal(t, "cc-coding", got.SelectedAlias)

	// The rollback: manual mode on the same database.
	cfg.Routing.Mode = settings.RoutingModeManual
	rolled := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, st, aff, dec)

	after, err := rolled.Route(ctx, routeReq("s2"))
	require.NoError(t, err)
	assert.Empty(t, after.SelectedAlias, "the rollback did not stop the automatic routing")
	assert.Equal(t, routing.ReasonManualModeNoRoute, after.NoRouteReasonCode)

	snaps, err := st.LatestQuotaSnapshot(ctx)
	require.NoError(t, err)
	providers := []string{}
	for _, s := range snaps {
		providers = append(providers, s.Provider)
	}
	assert.Contains(t, providers, "commandcode", "the rollback dropped the quota history")
}
