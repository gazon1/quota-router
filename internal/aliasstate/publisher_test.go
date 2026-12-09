package aliasstate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStore is the controller_state surface, in memory.
type fakeStore struct {
	values map[string]string
}

func (f *fakeStore) SaveControllerState(_ context.Context, key, value string, _ time.Time) error {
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

	p.Publish(doc(0, now, 600))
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
	restarted.Publish(doc(0, now, 600))
	assert.Equal(t, 2, restarted.Get().Version)
}

func TestRehydrateStaleDocIsNotServed(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }
	p.Publish(doc(0, now.Add(-time.Hour), 60))

	restarted := NewPublisher().WithStore(store)
	restarted.now = func() time.Time { return now }
	require.NoError(t, restarted.Rehydrate(context.Background()))

	assert.Nil(t, restarted.Get(), "a stale persisted doc must not be served")
	// The version is still restored, so the next publish cannot roll back.
	restarted.Publish(doc(0, now, 600))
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
			p.Publish(doc(0, tc.observedAt, 60))
			if tc.wantServed {
				assert.NotNil(t, p.Get())
			} else {
				assert.Nil(t, p.Get(), "a doc outside its max age must not be served")
			}
		})
	}
}
