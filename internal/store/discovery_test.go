package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The last good refresh is on disk: a restart reads it back, so a provider
// that is down right after the restart does not lose its catalogue.
func TestTheLastGoodDiscoverySurvivesARestart(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State: DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &at, LastAttemptAt: at},
		Entries: []DiscoveryEntry{
			{Provider: "commandcode", ModelID: "a", FirstSeenAt: at, LastSeenAt: at},
			{Provider: "commandcode", ModelID: "b", FirstSeenAt: at, LastSeenAt: at},
		},
		Established: true,
	}))

	states, err := s.DiscoveryStates(ctx)
	require.NoError(t, err)
	require.Contains(t, states, "commandcode")
	assert.Equal(t, "ok", states["commandcode"].State)
	require.NotNil(t, states["commandcode"].LastSuccessAt)
	assert.True(t, at.Equal(*states["commandcode"].LastSuccessAt))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["commandcode"], 2)

	// A failed refresh reports the failure and leaves the last good result
	// alone: the models of the last good refresh are still there.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State: DiscoveryState{Provider: "commandcode", State: "degraded", Error: "unavailable", LastAttemptAt: at.Add(time.Minute)},
	}))
	states, err = s.DiscoveryStates(ctx)
	require.NoError(t, err)
	assert.Equal(t, "degraded", states["commandcode"].State)
	assert.Equal(t, "unavailable", states["commandcode"].Error)
	require.NotNil(t, states["commandcode"].LastSuccessAt, "the last good refresh must survive a failure")
	entries, err = s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	assert.Len(t, entries["commandcode"], 2, "a failed refresh must not erase the models of the last good one")
}

// A refresh is one transaction: the state and the models either both land or
// neither does. A write that fails halfway leaves the last good result
// alone.
// A model the provider no longer lists is marked absent and stays in the
// observed catalogue until the grace passes: one listing that lost a model
// does not delete its history.
func TestADisappearedModelWaitsForTheGrace(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
		Grace:       24 * time.Hour,
	}))

	// The provider stops listing the model. The record stays, marked absent.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1, "the model stays in the observed catalogue during the grace")
	require.NotNil(t, entries["p"][0].AbsentSince)
	assert.True(t, at.Add(time.Hour).Equal(*entries["p"][0].AbsentSince))

	// The grace passes: the model leaves the observed catalogue.
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(48 * time.Hour)},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	entries, err = s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	assert.Empty(t, entries["p"], "the model leaves the observed catalogue when the grace passes")
}

// A model the provider lists again is not absent any more: the absence is
// the fact of an observation and it is withdrawn by a later one.
func TestAModelThatComesBackIsNotAbsent(t *testing.T) {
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
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(2 * time.Hour)},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at.Add(2 * time.Hour)}},
		Established: true,
		Grace:       24 * time.Hour,
	}))
	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["p"], 1)
	assert.Nil(t, entries["p"][0].AbsentSince, "a model the provider lists again is not absent")
}

// A refresh without a grace removes the model at once: the grace is a
// policy of the deployment, and a deployment that sets none keeps the
// behaviour it had.
func TestARefreshWithoutAGraceRemovesTheModelAtOnce(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "p", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "p", State: "ok", LastAttemptAt: at.Add(time.Hour)},
		Established: true,
	}))
	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	assert.Empty(t, entries["p"], "without a grace the model leaves the observed catalogue at once")
}

func TestAFailedRefreshCommitsNothing(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &at, LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))

	// The write of the state fails, so the transaction that carries the
	// models of the refresh as well has to fail with it.
	for _, trigger := range []string{
		`CREATE TRIGGER fail_state_insert BEFORE INSERT ON model_discovery_state BEGIN SELECT RAISE(ABORT, 'no state'); END`,
		`CREATE TRIGGER fail_state_update BEFORE UPDATE ON model_discovery_state BEGIN SELECT RAISE(ABORT, 'no state'); END`,
	} {
		_, err := s.db.ExecContext(ctx, trigger)
		require.NoError(t, err)
	}

	later := at.Add(time.Hour)
	err := s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &later, LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "b", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
	})
	require.Error(t, err, "the failed transaction must be reported")

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["commandcode"], 1, "the models of the failed refresh must not be committed")
	assert.Equal(t, "a", entries["commandcode"][0].ModelID)

	states, err := s.DiscoveryStates(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ok", states["commandcode"].State)
	assert.True(t, at.Equal(*states["commandcode"].LastSuccessAt), "the last good refresh must survive the failed one")
}

// A restart reads the last confirmed result back: the models of the last
// good refresh and the state that goes with them.
func TestTheLastConfirmedDiscoverySurvivesARestart(t *testing.T) {
	ctx := context.Background()
	s, path := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &at, LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))
	require.NoError(t, s.Close())

	restarted, err := Open(Config{Path: filepath.Clean(path), BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err)
	defer restarted.Close()

	entries, err := restarted.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["commandcode"], 1)
	assert.Equal(t, "a", entries["commandcode"][0].ModelID)
	states, err := restarted.DiscoveryStates(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ok", states["commandcode"].State)
	require.NotNil(t, states["commandcode"].LastSuccessAt)
}

// A refresh that establishes a listing replaces the listing of the provider:
// a model the provider no longer lists is gone from the provider. The first
// time a model was seen survives the refresh.
func TestARefreshReplacesTheListingOfTheProvider(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &at, LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))
	later := at.Add(time.Hour)
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &later, LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "b", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["commandcode"], 1)
	assert.Equal(t, "b", entries["commandcode"][0].ModelID)
}

// The first time a model was seen is kept across the refreshes, so the age of
// a model in the catalogue is not lost.
func TestTheFirstSeenTimeOfAModelSurvivesARefresh(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := at.Add(time.Hour)

	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &at, LastAttemptAt: at},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "a", FirstSeenAt: at, LastSeenAt: at}},
		Established: true,
	}))
	require.NoError(t, s.SaveDiscovery(ctx, DiscoveryRefresh{
		State:       DiscoveryState{Provider: "commandcode", State: "ok", LastSuccessAt: &later, LastAttemptAt: later},
		Entries:     []DiscoveryEntry{{Provider: "commandcode", ModelID: "a", FirstSeenAt: later, LastSeenAt: later}},
		Established: true,
	}))

	entries, err := s.DiscoveryEntries(ctx)
	require.NoError(t, err)
	require.Len(t, entries["commandcode"], 1)
	assert.True(t, at.Equal(entries["commandcode"][0].FirstSeenAt), "the first time the model was seen is kept")
	assert.True(t, later.Equal(entries["commandcode"][0].LastSeenAt), "the last time the model was seen is updated")
}
