package application

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// fakeObserver records what the routing path reports.
type fakeObserver struct {
	decisions []observerDecision
	switches  []observerSwitch
}

type observerDecision struct {
	outcome   string
	provider  string
	alias     string
	taskClass string
}

type observerSwitch struct {
	from string
	to   string
}

func (o *fakeObserver) RouteDecision(outcome, provider, alias, taskClass string, _ time.Duration) {
	o.decisions = append(o.decisions, observerDecision{outcome, provider, alias, taskClass})
}

func (o *fakeObserver) RouteSwitch(fromProvider, toProvider string) {
	o.switches = append(o.switches, observerSwitch{from: fromProvider, to: toProvider})
}

func TestRouteReportsDecisionToObserver(t *testing.T) {
	svc, _, _, _ := newTestService()
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	req := routeReq("s1")
	req.TaskClass = routing.TaskCoding
	_, err := svc.Route(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, obs.decisions, 1)
	assert.Equal(t, "selected", obs.decisions[0].outcome)
	assert.Equal(t, "cc-coding", obs.decisions[0].alias)
	assert.Equal(t, "commandcode", obs.decisions[0].provider)
	assert.Equal(t, string(routing.TaskCoding), obs.decisions[0].taskClass)
	assert.Empty(t, obs.switches, "a first route is not a switch")
}

// A session pinned to a route that is no longer usable moves to another one:
// that move is the switch, and it names the provider it came from.
func TestRouteReportsProviderSwitch(t *testing.T) {
	cfg := testConfig()
	state := &fakeState{
		snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaExhausted, 0)},
		health: []store.HealthRecord{
			healthRec("commandcode", store.Healthy),
			healthRec("minimax", store.Healthy),
		},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{
		"s1": {SessionID: "s1", Alias: "mm-fast", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()},
	}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()}, state, aff, &fakeDecisions{})
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)

	require.Len(t, obs.switches, 1)
	assert.Equal(t, "minimax", obs.switches[0].from)
	assert.Equal(t, "commandcode", obs.switches[0].to)
}

// A route that failed is reported as an error, not as a decision without a
// route: the two are different facts.
func TestRouteReportsErrorToObserver(t *testing.T) {
	svc, _, _, _ := newTestService()
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	svc.decisions = nil
	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)

	require.Len(t, obs.decisions, 1)
	assert.Equal(t, "error", obs.decisions[0].outcome)
	assert.Empty(t, obs.decisions[0].alias)
}
