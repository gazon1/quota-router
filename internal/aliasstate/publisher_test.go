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
	readErr error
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
	if f.readErr != nil {
		return "", false, f.readErr
	}
	v, ok := f.values[key]
	return v, ok, nil
}

func doc(version int, chosen string, observedAt time.Time, maxAge int) DecisionDoc {
	return DecisionDoc{
		Version:          version,
		ObservedAt:       observedAt,
		MaxAgeSeconds:    maxAge,
		ChosenDeployment: chosen,
	}
}

func TestPublishPersistsAndRehydrates(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }

	require.NoError(t, p.Publish(context.Background(), doc(0, "a", now, 600)))
	require.NotNil(t, p.Get())
	assert.Contains(t, store.values, StateKey, "published doc was not persisted")

	restarted := NewPublisher().WithStore(store)
	restarted.now = func() time.Time { return now }
	require.NoError(t, restarted.Rehydrate(context.Background()))

	got := restarted.Get()
	require.NotNil(t, got, "a persisted fresh doc was not served after restart")
	assert.Equal(t, 1, got.Version)
	assert.Equal(t, "a", got.ChosenDeployment)

	// The version continues from the persisted one instead of restarting at 1,
	// which the plugin would reject as a rollback.
	require.NoError(t, restarted.Publish(context.Background(), doc(0, "b", now, 600)))
	assert.Equal(t, 2, restarted.Get().Version)
}

// The version contract mirrors what the plugin accepts: a new version is
// published, an identical doc is idempotent, and a same-version change or a
// rollback is a conflict.
func TestPublishVersionContract(t *testing.T) {
	now := time.Now().UTC()
	p := NewPublisher()
	p.now = func() time.Time { return now }
	first := doc(0, "a", now, 600)
	require.NoError(t, p.Publish(context.Background(), first))
	require.Equal(t, 1, p.Get().Version)

	// Identical content at the same version is idempotent.
	same := p.Get()
	require.NoError(t, p.Publish(context.Background(), *same))
	assert.Equal(t, 1, p.Get().Version)

	// Same version, different content: the plugin would reject it.
	changed := *same
	changed.ChosenDeployment = "b"
	assert.ErrorIs(t, p.Publish(context.Background(), changed), ErrVersionConflict)
	assert.Equal(t, "a", p.Get().ChosenDeployment, "the conflicting doc must not be served")

	// An older version is a rollback.
	assert.ErrorIs(t, p.Publish(context.Background(), doc(1, "z", now, 600)), ErrVersionConflict)

	// A higher version is published.
	require.NoError(t, p.Publish(context.Background(), doc(5, "c", now, 600)))
	assert.Equal(t, 5, p.Get().Version)
	assert.Equal(t, "c", p.Get().ChosenDeployment)
}

// A failed write keeps the last successfully published doc served (it is the
// last committed decision) and does not advance the version.
func TestPublishPersistenceFailureKeepsLastCommittedState(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }
	require.NoError(t, p.Publish(context.Background(), doc(0, "a", now, 600)))

	store.saveErr = errors.New("disk I/O error")
	require.Error(t, p.Publish(context.Background(), doc(0, "b", now, 600)))

	got := p.Get()
	require.NotNil(t, got)
	assert.Equal(t, "a", got.ChosenDeployment, "the last committed doc must stay served")
	assert.Equal(t, 1, got.Version, "the failed version must not advance")

	// Once the store recovers the next publish continues from the last
	// committed version, never from the one that failed.
	store.saveErr = nil
	require.NoError(t, p.Publish(context.Background(), doc(0, "c", now, 600)))
	assert.Equal(t, 2, p.Get().Version)
	assert.Equal(t, "c", p.Get().ChosenDeployment)
}

func TestRehydrateStaleDocIsNotServed(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeStore{}
	p := NewPublisher().WithStore(store)
	p.now = func() time.Time { return now }
	require.NoError(t, p.Publish(context.Background(), doc(0, "a", now.Add(-time.Hour), 60)))

	restarted := NewPublisher().WithStore(store)
	restarted.now = func() time.Time { return now }
	require.NoError(t, restarted.Rehydrate(context.Background()))

	assert.Nil(t, restarted.Get(), "a stale persisted doc must not be served")
	// The version is still restored, so the next publish cannot roll back.
	require.NoError(t, restarted.Publish(context.Background(), doc(0, "b", now, 600)))
	assert.Equal(t, 2, restarted.Get().Version)
}

func TestRehydrateWithoutPersistedState(t *testing.T) {
	p := NewPublisher().WithStore(&fakeStore{})
	require.NoError(t, p.Rehydrate(context.Background()))
	assert.Nil(t, p.Get())
}

// A stored doc that cannot be read, decoded or validated is an error: starting
// with a reset version would republish version 1 and the plugin would reject it.
func TestRehydrateCorruptStateIsAnError(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name  string
		store *fakeStore
	}{
		{"read error", &fakeStore{readErr: errors.New("database is closed")}},
		{"empty value", &fakeStore{values: map[string]string{StateKey: ""}}},
		{"bad json", &fakeStore{values: map[string]string{StateKey: "{"}}},
		{"invalid doc", &fakeStore{values: map[string]string{StateKey: `{"version":0}`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPublisher().WithStore(tc.store)
			p.now = func() time.Time { return now }
			assert.Error(t, p.Rehydrate(context.Background()))
			assert.Nil(t, p.Get())
		})
	}
}

// An identical republish is idempotent, but persist still runs: a caller may
// use it as the transaction that commits the rest of the outcome.
func TestPublishWithIdempotentStillPersists(t *testing.T) {
	now := time.Now().UTC()
	p := NewPublisher()
	p.now = func() time.Time { return now }
	doc := doc(0, "a", now, 600)

	var persisted []string
	persist := func(_ DecisionDoc, canonical string) error {
		persisted = append(persisted, canonical)
		return nil
	}
	first, err := p.PublishWith(context.Background(), doc, persist)
	require.NoError(t, err)
	require.Len(t, persisted, 1)

	again, err := p.PublishWith(context.Background(), first, persist)
	require.NoError(t, err)
	assert.Equal(t, first.Version, again.Version)
	assert.Len(t, persisted, 2, "persist must run again for an idempotent doc")
	assert.Equal(t, persisted[0], persisted[1])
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
			require.NoError(t, p.Publish(context.Background(), doc(0, "a", tc.observedAt, 60)))
			if tc.wantServed {
				assert.NotNil(t, p.Get())
			} else {
				assert.Nil(t, p.Get(), "a doc outside its max age must not be served")
			}
		})
	}
}
