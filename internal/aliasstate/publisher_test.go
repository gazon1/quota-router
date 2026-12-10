package aliasstate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStore is the controller_state surface, in memory.
type fakeStore struct {
	values  map[string]string
	saveErr error
}

func (f *fakeStore) SaveControllerState(_ context.Context, key, value string, _ time.Time) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[key] = value
	return nil
}

func (f *fakeStore) ControllerState(_ context.Context, key string) (string, bool, error) {
	v, ok := f.values[key]
	return v, ok, nil
}

func doc(version int, observedAt time.Time, maxAge int) DecisionDoc {
	return DecisionDoc{
		Version:          version,
		ObservedAt:       observedAt,
		MaxAgeSeconds:    maxAge,
		ChosenDeployment: "openai/slice-upstream-a",
	}
}

func TestPublishPersistsAndRehydrates(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }

	require.NoError(t, p.Publish(context.Background(), doc(0, now, 600)))
	require.NotNil(t, p.Get())
	assert.Contains(t, store.values, StateKey, "published doc was not persisted")

	restarted := NewPublisher().WithStore(store)
	restarted.now = func() time.Time { return now }
	require.NoError(t, restarted.Rehydrate(context.Background()))

	got := restarted.Get()
	require.NotNil(t, got, "a persisted fresh doc was not served after restart")
	assert.Equal(t, 1, got.Version)
	assert.Equal(t, "openai/slice-upstream-a", got.ChosenDeployment)

	// The version continues from the persisted one instead of restarting at 1,
	// which the plugin would reject as a rollback.
	require.NoError(t, restarted.Publish(context.Background(), doc(0, now, 600)))
	assert.Equal(t, 2, restarted.Get().Version)
}

// A failed persistence must not leave an older decision served: it could
// contradict the routing decision that was just returned. The state is
// dropped (503) and the version counter does not advance.
func TestPublishPersistenceFailureClearsServedState(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }
	require.NoError(t, p.Publish(context.Background(), doc(0, now, 600)))

	store.saveErr = errors.New("disk I/O error")
	err := p.Publish(context.Background(), doc(0, now, 600))
	require.Error(t, err, "a failed persistence must be reported")

	assert.Nil(t, p.Get(), "an older decision must not stay served after a failed publish")

	// Once the store recovers the next publish continues from the last durable
	// version, never from the one that failed.
	store.saveErr = nil
	require.NoError(t, p.Publish(context.Background(), doc(0, now, 600)))
	assert.Equal(t, 2, p.Get().Version)
}

func TestRehydrateStaleDocIsNotServed(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }
	require.NoError(t, p.Publish(context.Background(), doc(0, now.Add(-time.Hour), 60)))

	restarted := NewPublisher().WithStore(store)
	restarted.now = func() time.Time { return now }
	require.NoError(t, restarted.Rehydrate(context.Background()))

	assert.Nil(t, restarted.Get(), "a stale persisted doc must not be served")
	// The version is still restored, so the next publish cannot roll back.
	require.NoError(t, restarted.Publish(context.Background(), doc(0, now, 600)))
	assert.Equal(t, 2, restarted.Get().Version)
}

func TestRehydrateWithoutPersistedState(t *testing.T) {
	p := NewPublisher().WithStore(&fakeStore{})
	require.NoError(t, p.Rehydrate(context.Background()))
	assert.Nil(t, p.Get())
}

func TestGetRejectsStaleAndFutureDocs(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name       string
		observedAt time.Time
		wantServed bool
	}{
		{"stale", now.Add(-time.Hour), false},
		{"future-dated", now.Add(time.Hour), false},
		{"fresh", now, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPublisher()
			p.now = func() time.Time { return now }
			require.NoError(t, p.Publish(context.Background(), doc(0, tc.observedAt, 60)))
			if tc.wantServed {
				assert.NotNil(t, p.Get())
			} else {
				assert.Nil(t, p.Get(), "a doc outside its max age must not be served")
			}
		})
	}
}
