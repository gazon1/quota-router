package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/aliasstate"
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

// A failed publication is reported once as an error and is not counted as a
// selected route or a provider switch: one attempt, one observer event. The
// previous committed doc stays served and the new one is never exposed.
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

// The failure is reported as an error, and the doc that was committed before it
// keeps being served: LiteLLM keeps enforcing the last successful decision.
func TestRoutePublishFailureKeepsLastCommittedDoc(t *testing.T) {
	svc, _, _, _ := newTestService()
	store := &switchableAliasStore{}
	pub := aliasstate.NewPublisher().WithStore(store)
	svc.SetAliasPublisher(pub)

	require.NoError(t, pub.Publish(context.Background(), aliasstate.DecisionDoc{
		ObservedAt: time.Now().UTC(), MaxAgeSeconds: 600, ChosenDeployment: "openai/committed",
	}))
	store.failing = true

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)

	got := pub.Get()
	require.NotNil(t, got)
	assert.Equal(t, "openai/committed", got.ChosenDeployment)
	assert.Equal(t, 1, got.Version, "the failed publication must not advance the version")
}

// Without a publisher the same route succeeds and reports the selection.
func TestRouteWithoutPublisherStillReportsSelection(t *testing.T) {
	svc, _, _, _ := newTestService()
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Len(t, obs.decisions, 1)
	assert.Equal(t, "selected", obs.decisions[0].outcome)
}

var _ = routing.TaskCoding
var _ = store.QuotaAvailable
