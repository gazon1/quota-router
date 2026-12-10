package application

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// failingAliasStore fails every write, so publication always errors.
type failingAliasStore struct{}

func (failingAliasStore) SaveControllerState(context.Context, string, string, time.Time) error {
	return errors.New("disk I/O error")
}

func (failingAliasStore) ControllerState(context.Context, string) (string, bool, error) {
	return "", false, nil
}

// failingOutcome is a committer that fails every commit, standing in for a
// store transaction that cannot be committed.
type failingOutcome struct{ calls int }

func (f *failingOutcome) CommitRouteOutcome(context.Context, store.RouteOutcome) error {
	f.calls++
	return errors.New("commit failed")
}

// A failed publication is reported once as an error and is not counted as a
// selected route or a provider switch: one attempt, one observer event.
func TestRoutePublishFailureReportsOneErrorEvent(t *testing.T) {
	svc, _, _, _ := newTestService()
	pub := aliasstate.NewPublisher().WithStore(failingAliasStore{})
	svc.SetAliasPublisher(pub)
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err, "a failed publication must fail the route")

	require.Len(t, obs.decisions, 1, "one attempt is one observer event: %+v", obs.decisions)
	assert.Equal(t, "error", obs.decisions[0].outcome)
	assert.Empty(t, obs.switches, "a failed attempt is not a switch")
	assert.Nil(t, pub.Get(), "a failed publication must not be served")
}

// With the transactional committer, a failed commit leaves no pin, no audit row
// and no served alias doc: the routing outcome is all or nothing.
func TestRouteOutcomeCommitFailureLeavesNoState(t *testing.T) {
	svc, _, aff, dec := newTestService()
	pub := aliasstate.NewPublisher()
	svc.SetAliasPublisher(pub)
	outcome := &failingOutcome{}
	svc.WithRouteOutcome(outcome)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)

	assert.Equal(t, 1, outcome.calls, "the outcome must be committed through one call")
	assert.Empty(t, aff.m, "no pin may survive a failed commit")
	assert.Empty(t, dec.records, "no audit row may survive a failed commit")
	assert.Nil(t, pub.Get(), "no alias doc may be served after a failed commit")
}

// A successful commit installs the doc in the publisher and reports the route.
func TestRouteOutcomeCommitPublishesOnSuccess(t *testing.T) {
	svc, _, _, _ := newTestService()
	pub := aliasstate.NewPublisher()
	svc.SetAliasPublisher(pub)
	committed := &recordingOutcome{}
	svc.WithRouteOutcome(committed)

	decision, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, 1, committed.calls)
	assert.Equal(t, "cc-coding", decision.SelectedAlias)
	require.NotNil(t, pub.Get())
	assert.Equal(t, "cc-coding", committed.last.Affinity.Alias)
}

// recordingOutcome is a committer that records the outcome it was given.
type recordingOutcome struct {
	calls int
	last  store.RouteOutcome
}

func (r *recordingOutcome) CommitRouteOutcome(_ context.Context, o store.RouteOutcome) error {
	r.calls++
	r.last = o
	return nil
}

// The production transactional path must carry one ticket through every
// representation of the decision: the returned Decision, the stored audit
// payload and the alias DecisionDoc committed in the same SQLite transaction.
func TestTransactionalRouteCarriesOneTicketAcrossDecisionAuditAndDoc(t *testing.T) {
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
	pub := aliasstate.NewPublisher().WithStore(st)
	require.NoError(t, pub.Rehydrate(ctx))
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()}, st, st, st).WithRouteOutcome(st)
	svc.SetAliasPublisher(pub)

	decision, err := svc.Route(ctx, routeReq("s1"))
	require.NoError(t, err)
	require.NotEmpty(t, decision.Ticket, "the returned decision has no ticket")

	doc := pub.Get()
	require.NotNil(t, doc, "the committed alias doc is not served")
	assert.Equal(t, decision.Ticket, doc.Ticket, "Decision and served DecisionDoc tickets differ")

	raw, ok, err := st.ControllerState(ctx, aliasstate.StateKey)
	require.NoError(t, err)
	require.True(t, ok, "the transactional alias doc was not persisted")
	var persisted aliasstate.DecisionDoc
	require.NoError(t, json.Unmarshal([]byte(raw), &persisted))
	assert.Equal(t, decision.Ticket, persisted.Ticket, "persisted DecisionDoc ticket differs")

	records, err := st.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, records, 1, "the transactional audit row was not persisted")
	var auditPayload routing.Decision
	require.NoError(t, json.Unmarshal([]byte(records[0].Payload), &auditPayload))
	assert.Equal(t, decision.Ticket, auditPayload.Ticket, "audit payload ticket differs")
	assert.Equal(t, decision.DecisionID, auditPayload.DecisionID, "audit payload names another decision")
}

// A CSPRNG failure must abort routing before the transactional outcome is
// committed, so no empty or uncorrelated ticket is published.
func TestDecisionTicketGenerationFailureStopsBeforePublish(t *testing.T) {
	svc, _, aff, dec := newTestService()
	pub := aliasstate.NewPublisher()
	svc.SetAliasPublisher(pub)
	committed := &recordingOutcome{}
	svc.WithRouteOutcome(committed)
	svc.newTicket = func() (string, error) {
		return "", errors.New("entropy unavailable")
	}
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	decision, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err, "routing succeeded without a ticket")
	assert.Contains(t, err.Error(), "entropy unavailable")
	assert.Empty(t, decision.Ticket)

	assert.Equal(t, 0, committed.calls, "the outcome was committed despite ticket failure")
	assert.Empty(t, aff.m, "a pin was written despite ticket failure")
	assert.Empty(t, dec.records, "an audit row was written despite ticket failure")
	assert.Nil(t, pub.Get(), "a decision was published despite ticket failure")
	require.Len(t, obs.decisions, 1)
	assert.Equal(t, "error", obs.decisions[0].outcome)
}

// The handoff document must publish LiteLLM's deployment identity
// (litellm_params.model), not the public model_name or routing alias. RoutingContext
// candidate_models carries the deployment identity, so the plugin can match it
// only when these two values come from the same namespace.
func TestAliasDecisionDocUsesLiteLLMDeploymentIdentity(t *testing.T) {
	cfg := testConfig()
	cfg.LiteLLM.ModelAliases["fast"] = config.Model{
		Model:      "minimax/MiniMax-M2.7",
		Deployment: "openai/MiniMax-M2.7",
		Capabilities: config.Capabilities{
			Streaming:   config.CapabilitySupported,
			ToolCalling: config.CapabilitySupported,
		},
	}
	cfg.LiteLLM.ModelAliases["free-coding"] = config.Model{
		Model:      "commandcode/stealth/glyph-cluster:free",
		Deployment: "openai/stealth/glyph-cluster:free",
		Capabilities: config.Capabilities{
			Streaming:   config.CapabilitySupported,
			ToolCalling: config.CapabilitySupported,
		},
	}
	svc, _, _, _ := newTestServiceWith(cfg)

	for alias, want := range map[string]string{
		"fast":        "openai/MiniMax-M2.7",
		"free-coding": "openai/stealth/glyph-cluster:free",
	} {
		doc, err := svc.aliasDecisionDoc(routing.Decision{
			SelectedAlias: alias,
			Ticket:        "ticket-" + alias,
		})
		require.NoError(t, err)
		assert.Equal(t, want, doc.ChosenDeployment, "alias %s published the wrong deployment identity", alias)
	}
}

// Publishing must fail closed when an alias has no explicit LiteLLM deployment
// identity. Falling back to the public model name reintroduces the namespace
// mismatch the deployment field exists to prevent.
func TestAliasDecisionDocRejectsMissingDeploymentIdentity(t *testing.T) {
	cfg := testConfig()
	cfg.LiteLLM.ModelAliases["cc-coding"] = config.Model{
		Model: "commandcode/glyph:free",
	}
	svc, _, _, _ := newTestServiceWith(cfg)

	_, err := svc.aliasDecisionDoc(routing.Decision{
		SelectedAlias: "cc-coding",
		Ticket:        "ticket-missing-deployment",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deployment identity")
}

func TestAliasDecisionDocRejectsUnknownAlias(t *testing.T) {
	svc, _, _, _ := newTestService()
	_, err := svc.aliasDecisionDoc(routing.Decision{
		SelectedAlias: "not-in-the-catalogue",
		Ticket:        "ticket-unknown-alias",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the catalogue")
}
