package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQueryUsageForAnalysisBoundsTheWindow proves that an analysis query
// reads the events of one window and nothing else.
func TestQueryUsageForAnalysisBoundsTheWindow(t *testing.T) {
	s, _ := openMigrated(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, at := range []time.Time{now.Add(-3 * time.Hour), now.Add(-2 * time.Hour), now.Add(-time.Hour)} {
		require.NoError(t, s.SaveUsageRecord(ctx, UsageRecord{
			Source: "test", Provider: "commandcode", Model: "cc-coding", TaskClass: "coding",
			ObservedAt: at, LatencyMS: int64Ptr(120), Outcome: OutcomeSuccess,
		}))
	}
	require.NoError(t, s.SaveUsageRecord(ctx, UsageRecord{
		Source: "test", Provider: "minimax", Model: "mm-general",
		ObservedAt: now.Add(-90 * time.Minute), LatencyMS: int64Ptr(300), Outcome: OutcomeSuccess,
	}))

	recs, err := s.QueryUsageForAnalysis(ctx, UsageAnalysisQuery{Since: now.Add(-2 * time.Hour), Until: now})
	require.NoError(t, err)
	require.Len(t, recs, 3)
	// Newest first: a truncated analysis describes the recent end of the window.
	assert.Equal(t, now.Add(-time.Hour).UTC(), recs[0].ObservedAt.UTC())
	assert.Equal(t, "commandcode", recs[0].Provider)

	// The filters narrow the window further.
	recs, err = s.QueryUsageForAnalysis(ctx, UsageAnalysisQuery{Since: now.Add(-2 * time.Hour), Until: now, Provider: "minimax"})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, "mm-general", recs[0].Model)

	recs, err = s.QueryUsageForAnalysis(ctx, UsageAnalysisQuery{Since: now.Add(-2 * time.Hour), Until: now, TaskClass: "coding"})
	require.NoError(t, err)
	require.Len(t, recs, 2)

	// The limit keeps the newest events.
	recs, err = s.QueryUsageForAnalysis(ctx, UsageAnalysisQuery{Since: now.Add(-4 * time.Hour), Until: now, Limit: 2})
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, now.Add(-time.Hour).UTC(), recs[0].ObservedAt.UTC())

	// A limit above the cap is capped, not refused.
	recs, err = s.QueryUsageForAnalysis(ctx, UsageAnalysisQuery{Since: now.Add(-4 * time.Hour), Until: now, Limit: MaxUsageAnalysisLimit * 10})
	require.NoError(t, err)
	assert.Len(t, recs, 4)
}

// TestPerformanceSessionStateRoundTrip proves that the hysteresis state is
// stored and read back unchanged.
func TestPerformanceSessionStateRoundTrip(t *testing.T) {
	s, _ := openMigrated(t)
	ctx := context.Background()
	now := time.Now().UTC()

	_, ok, err := s.PerformanceSession(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok, "an unknown session has no state")

	switched := now.Add(-time.Minute)
	until := now.Add(29 * time.Minute)
	require.NoError(t, s.SavePerformanceSessionState(ctx, PerformanceSessionState{
		SessionID: "s1", Route: "cc-fast", SwitchedAt: &switched, CooldownUntil: &until, UpdatedAt: now,
	}))

	got, ok, err := s.PerformanceSession(ctx, "s1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "cc-fast", got.Route)
	require.NotNil(t, got.SwitchedAt)
	assert.Equal(t, switched.UTC(), got.SwitchedAt.UTC())
	require.NotNil(t, got.CooldownUntil)
	assert.Equal(t, until.UTC(), got.CooldownUntil.UTC())

	// The state of a session without a switch carries no timestamps.
	require.NoError(t, s.SavePerformanceSessionState(ctx, PerformanceSessionState{
		SessionID: "s2", UpdatedAt: now,
	}))
	got, ok, err = s.PerformanceSession(ctx, "s2")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, got.Route)
	assert.Nil(t, got.SwitchedAt)
	assert.Nil(t, got.CooldownUntil)

	// A session id is required.
	require.Error(t, s.SavePerformanceSessionState(ctx, PerformanceSessionState{UpdatedAt: now}))

	// The state is deleted with the session.
	require.NoError(t, s.DeletePerformanceSession(ctx, "s1"))
	_, ok, err = s.PerformanceSession(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok)
	// Deleting an absent state is not an error.
	require.NoError(t, s.DeletePerformanceSession(ctx, "s1"))
}
