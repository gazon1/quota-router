package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/aliasstate"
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

// switchableAliasStore behaves like the real store until failing is set.
type switchableAliasStore struct {
	failing bool
	values  map[string]string
}

func (s *switchableAliasStore) SaveControllerState(_ context.Context, key, value string, _ time.Time) error {
	if s.failing {
		return errors.New("disk I/O error")
	}
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[key] = value
	return nil
}

func (s *switchableAliasStore) ControllerState(_ context.Context, key string) (string, bool, error) {
	v, ok := s.values[key]
	return v, ok, nil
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
