package application

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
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

// togglableOutcome fails while failing is set, like a store whose transaction
// cannot commit.
type togglableOutcome struct {
	failing bool
	calls   int
}

type countingOutcome struct {
	inner RouteOutcomeCommitter
	calls int
}

func (c *countingOutcome) CommitRouteOutcome(ctx context.Context, o store.RouteOutcome) error {
	c.calls++
	return c.inner.CommitRouteOutcome(ctx, o)
}

func (t *togglableOutcome) CommitRouteOutcome(context.Context, store.RouteOutcome) error {
	t.calls++
	if t.failing {
		return errors.New("commit failed")
	}
	return nil
}

// A failed transactional commit must not move the publisher: it keeps serving
// the last committed doc, and a retry after recovery advances the version by
// exactly one.
func TestRouteOutcomeRollbackKeepsPublisherAndRetryAdvancesOnce(t *testing.T) {
	svc, _, _, _ := newTestService()
	pub := aliasstate.NewPublisher()
	svc.SetAliasPublisher(pub)
	outcome := &togglableOutcome{}
	svc.WithRouteOutcome(outcome)

	committed := aliasstate.DecisionDoc{
		ObservedAt: time.Now().UTC(), MaxAgeSeconds: 600, ChosenDeployment: "openai/old",
	}
	require.NoError(t, pub.Publish(context.Background(), committed))
	before := pub.Get()

	outcome.failing = true
	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)

	after := pub.Get()
	require.NotNil(t, after)
	assert.Equal(t, before.Version, after.Version, "a failed commit must not advance the version")
	assert.Equal(t, "openai/old", after.ChosenDeployment)

	outcome.failing = false
	_, err = svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, before.Version+1, pub.Get().Version, "the retry must advance exactly one version")
}

// The transactional path with the real SQLite store, real publisher and real
// RouteService. A trigger aborts the candidate insert after the decision row,
// proving that every part of the outcome rolls back and that the retry commits
// one complete outcome and one publisher version.
func TestRouteOutcomeIsAtomicThroughRealStoreAndPublisher(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "outcome.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, log)
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.Migrate(ctx))

	cfg := testConfig()
	cfg.Performance.Enabled = true
	cfg.Performance.Metric = "total_latency"
	cfg.Performance.Window = time.Hour
	cfg.Performance.MaxAge = time.Hour
	cfg.Performance.MinSamples = 1
	cfg.Performance.SustainedWindow = time.Minute
	cfg.Performance.Cooldown = time.Minute
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()}, modeState(), st, st)
	pub := aliasstate.NewPublisher().WithStore(st)
	svc.SetAliasPublisher(pub)
	outcome := &countingOutcome{inner: st}
	svc.WithPerformance(st).WithRouteOutcome(outcome)

	_, err = svc.Route(ctx, routeReq("initial"))
	require.NoError(t, err)
	before := pub.Get()
	require.NotNil(t, before)
	rawBefore, ok, err := st.ControllerState(ctx, aliasstate.StateKey)
	require.NoError(t, err)
	require.True(t, ok)

	// The trigger fails after the decision row and before the alias state write,
	// which is the middle of the real transaction.
	faultDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	require.NoError(t, err)
	defer faultDB.Close()
	_, err = faultDB.ExecContext(ctx, `
		CREATE TRIGGER fail_outcome
		BEFORE INSERT ON routing_decision_candidates
		WHEN NEW.alias = 'cc-coding'
		BEGIN SELECT RAISE(ABORT, 'forced outcome failure'); END;`)
	require.NoError(t, err)

	_, err = svc.Route(ctx, routeReq("failed-session"))
	require.Error(t, err, "the forced transaction failure was reported as success")
	assert.Equal(t, 2, outcome.calls, "a failed outcome was retried instead of returning the transaction error")
	afterFailure := pub.Get()
	require.NotNil(t, afterFailure)
	assert.Equal(t, before.Version, afterFailure.Version, "a failed commit moved the publisher")
	rawAfterFailure, ok, err := st.ControllerState(ctx, aliasstate.StateKey)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rawBefore, rawAfterFailure, "a failed commit changed the alias state")

	decisions, err := st.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	assert.Len(t, decisions, 1, "the failed decision was persisted")
	_, ok, err = st.SessionAffinity(ctx, "failed-session")
	require.NoError(t, err)
	assert.False(t, ok, "the failed outcome persisted affinity")
	_, ok, err = st.PerformanceSession(ctx, "failed-session")
	require.NoError(t, err)
	assert.False(t, ok, "the failed outcome persisted performance state")

	_, err = faultDB.ExecContext(ctx, `DROP TRIGGER fail_outcome`)
	require.NoError(t, err)
	decision, err := svc.Route(ctx, routeReq("failed-session"))
	require.NoError(t, err)
	require.NotEmpty(t, decision.DecisionID)
	assert.Equal(t, before.Version+1, pub.Get().Version, "the retry did not advance exactly one version")

	pin, ok, err := st.SessionAffinity(ctx, "failed-session")
	require.NoError(t, err)
	require.True(t, ok, "the retry did not persist affinity")
	assert.Equal(t, decision.SelectedAlias, pin.Alias)
	_, ok, err = st.PerformanceSession(ctx, "failed-session")
	require.NoError(t, err)
	assert.True(t, ok, "the retry did not persist performance state")
	decisions, err = st.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, decisions, 2)
	model, ok := cfg.Catalogue().Model(decision.SelectedAlias)
	require.True(t, ok)
	assert.Equal(t, model.Deployment, pub.Get().ChosenDeployment)
	assert.Equal(t, decision.DecisionID, pub.Get().DecisionID, "the retry's alias state names another decision")
}

// The request-scoped handoff must publish LiteLLM's deployment identity
// (litellm_params.model), not the public model_name or routing alias.
func TestSelectedDeploymentUsesLiteLLMIdentity(t *testing.T) {
	cfg := testConfig()
	cfg.LiteLLM.ModelAliases["fast"] = config.Model{
		Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7",
	}
	cfg.LiteLLM.ModelAliases["free-coding"] = config.Model{
		Model: "commandcode/stealth/glyph-cluster:free", Deployment: "openai/stealth/glyph-cluster:free",
	}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()},
		&fakeState{}, &fakeAffinity{m: map[string]store.SessionAffinity{}}, &fakeDecisions{})

	for alias, want := range map[string]string{
		"fast":        "openai/MiniMax-M2.7",
		"free-coding": "openai/stealth/glyph-cluster:free",
	} {
		got, err := svc.selectedDeployment(routing.Decision{SelectedAlias: alias})
		require.NoError(t, err)
		assert.Equal(t, want, got, "alias %s published the wrong deployment identity", alias)
	}
}

func TestSelectedDeploymentFailsClosedWithoutCatalogIdentity(t *testing.T) {
	cfg := testConfig()
	cfg.LiteLLM.ModelAliases["missing-deployment"] = config.Model{Model: "minimax/MiniMax-M2.7"}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.Catalogue()},
		&fakeState{}, &fakeAffinity{m: map[string]store.SessionAffinity{}}, &fakeDecisions{})

	_, err := svc.selectedDeployment(routing.Decision{SelectedAlias: "missing-deployment"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deployment identity")

	_, err = svc.selectedDeployment(routing.Decision{SelectedAlias: "not-in-catalogue"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the catalogue")
}
