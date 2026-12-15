package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An observation that was overtaken by a later one does not describe the
// provider any more: an older refresh writes nothing at all, and the state
// that is on the disk stays the one of the later refresh.
func TestAnOlderRefreshDoesNotOverwriteANewerOne(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := at.Add(time.Hour)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastSuccessAt: &later, LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
	}))

	// The refresh of an earlier moment arrives late. It names another model
	// and it does not name the model of the later refresh. The store says
	// that it did not apply it, so that the caller does not publish it.
	err := s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "degraded", Error: "unavailable", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "b", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	})
	require.ErrorIs(t, err, ErrRefreshSuperseded,
		"the store did not say that the older refresh was not applied")

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1, "the older refresh put a model of its own into the catalogue")
	assert.Equal(t, "a", entries["p"][0].ModelID)
	assert.True(t, later.Equal(entries["p"][0].LastSeenAt),
		"the older refresh moved the moment of the last sighting back")

	states, err := s.DiscoveryStates(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ok", states["p"].State, "the older refresh reported a failure over the newer state")
	assert.True(t, later.Equal(states["p"].LastAttemptAt),
		"the older refresh moved the moment of the last attempt back")
}

// An older refresh does not put a model back that a later refresh saw: the
// absence of a model is dated by the refresh that saw it missing, and a
// refresh of an earlier moment does not date it.
func TestAnOlderRefreshDoesNotPutAModelBackThatALaterOneSaw(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := at.Add(time.Hour)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastSuccessAt: &later, LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
		Grace:       24 * time.Hour,
	}))

	// The refresh of an earlier moment arrives late and it does not name the
	// model: it must not mark the model as absent.
	err := s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Established: true,
		Grace:       24 * time.Hour,
	})
	require.ErrorIs(t, err, ErrRefreshSuperseded,
		"the store did not say that the older refresh was not applied")

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1)
	assert.Nil(t, entries["p"][0].AbsentSince,
		"the older refresh marked a model absent that the later refresh saw")
}

// The grace of an absence is counted from the first refresh that saw the
// model missing: a refresh that sees it missing again does not start the
// grace over, and the model leaves the observed catalogue when the grace of
// the first absence has passed.
func TestTheGraceOfAnAbsenceIsCountedFromTheFirstAbsence(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	// The provider stops listing the model: the absence begins here.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	// The provider keeps on not listing it: the absence does not begin over.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(2 * time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1, "the model leaves the catalogue before the grace of the first absence has passed")
	require.NotNil(t, entries["p"][0].AbsentSince)
	assert.True(t, at.Add(time.Hour).Equal(*entries["p"][0].AbsentSince),
		"the second absence started the grace over")

	// The grace of the first absence has passed: the model leaves.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(25 * time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	entries, err = s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	assert.Empty(t, entries["p"], "the model leaves the observed catalogue when the grace of the first absence has passed")
}

// A refresh that failed does not remove the models that are absent: a
// provider that stops answering does not erase what it answered before, and
// the absence of a model is not a reason to remove it either.
func TestAFailedRefreshDoesNotRemoveTheAbsentModels(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))

	// The provider stops answering. The absence of the model stands, and the
	// model is not removed: the grace of the absence is not over yet.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "degraded", Error: "unavailable", LastAttemptAt: at.Add(2 * time.Hour)},
		Established: false,
		Grace:       24 * time.Hour,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1, "a failed refresh removed an absent model")
	require.NotNil(t, entries["p"][0].AbsentSince)
	assert.True(t, at.Add(time.Hour).Equal(*entries["p"][0].AbsentSince),
		"a failed refresh dated the absence of the model")
}

// A refresh describes one provider: an entry of another provider is refused
// instead of being written into the catalogue of that other provider.
func TestARefreshOfAnotherProviderIsRefused(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	err := s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "other", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	})
	require.Error(t, err, "a refresh of another provider is refused")

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	assert.Empty(t, entries["other"], "the entry was written into the catalogue of the other provider")
	assert.Empty(t, entries["p"], "the refused refresh wrote something")
}

// A provider that lists a model twice lists it once: the model is one model
// of the catalogue, and it is absent once.
func TestADuplicateModelOfOneRefreshIsOneModel(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State: DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries: []DiscoveryEntry{
			{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at},
			{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at},
		},
		Established: true,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1, "the model was counted twice")
	assert.Equal(t, "a", entries["p"][0].ModelID)
}

// The providers are independent of each other: the refresh of one of them
// says nothing about the others.
func TestTheProvidersAreIndependentOfEachOther(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := at.Add(time.Hour)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "q", State: "ok", LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "q", ModelID: "b", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1)
	require.Len(t, entries["q"], 1)
	assert.Equal(t, "a", entries["p"][0].ModelID)
	assert.Equal(t, "b", entries["q"][0].ModelID)
}
