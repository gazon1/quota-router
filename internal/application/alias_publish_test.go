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

// A failed publication is reported once as an error and is not counted as a
// selected route or a provider switch: one attempt, one observer event. Nothing
// is committed behind it either - no audit row, no pin, no hysteresis.
func TestRoutePublishFailureReportsOneErrorEvent(t *testing.T) {
	svc, _, aff, dec := newTestService()
	pub := aliasstate.NewPublisher().WithStore(failingAliasStore{})
	svc.SetAliasPublisher(pub)
	obs := &fakeObserver{}
	svc.SetObserver(obs)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err, "a failed publication must fail the route")

	require.Len(t, obs.decisions, 1, "one attempt is one observer event: %+v", obs.decisions)
	assert.Equal(t, "error", obs.decisions[0].outcome)
	assert.Empty(t, obs.switches, "a failed attempt is not a switch")
	assert.Nil(t, pub.Get())
	assert.Empty(t, aff.m, "affinity was pinned for a request that failed")
	assert.Empty(t, dec.records, "the decision was audited for a request that failed")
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
