package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limit of a query is bounded: zero means the default, and no query reads
// past the cap.
func TestBoundedLimit(t *testing.T) {
	cases := []struct {
		name                          string
		limit, defaultLimit, maxLimit int
		want                          int
	}{
		{"zero uses the default", 0, 100, 1000, 100},
		{"a negative limit uses the default", -5, 100, 1000, 100},
		{"a limit below the default is kept", 1, 100, 1000, 1},
		{"the cap itself is kept", 1000, 100, 1000, 1000},
		{"a limit above the cap is cut", 5000, 100, 1000, 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, boundedLimit(tc.limit, tc.defaultLimit, tc.maxLimit))
		})
	}
}

// The usage query filters by what the caller named and by nothing else: an
// empty decision filter matches every event, and the limit bounds the window.
func TestUsageQueryFiltersAndLimits(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	observed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	events := []UsageRecord{
		{RequestID: "r-1", Attempt: 1, Provider: "minimax", Model: "mm-fast", TaskClass: "coding",
			Source: "agent", Outcome: OutcomeSuccess, ObservedAt: observed, DecisionID: "dec-1"},
		{RequestID: "r-2", Attempt: 1, Provider: "anthropic", Model: "mm-slow", TaskClass: "routine",
			Source: "agent", Outcome: OutcomeSuccess, ObservedAt: observed.Add(time.Minute), DecisionID: "dec-2"},
		{RequestID: "r-3", Attempt: 1, Provider: "minimax", Model: "mm-fast", TaskClass: "coding",
			Source: "agent", Outcome: OutcomeSuccess, ObservedAt: observed.Add(2 * time.Minute), DecisionID: "dec-2"},
	}
	for _, e := range events {
		require.NoError(t, s.SaveUsageRecord(ctx, e), "SaveUsageRecord")
	}

	// Newest observation first.
	got, err := s.QueryUsageRecords(ctx, UsageQuery{})
	require.NoError(t, err, "QueryUsageRecords")
	require.Len(t, got, 3)
	assert.Equal(t, "r-3", got[0].RequestID)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{Provider: "minimax"})
	require.NoError(t, err, "QueryUsageRecords")
	require.Len(t, got, 2)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{TaskClass: "routine"})
	require.NoError(t, err, "QueryUsageRecords")
	require.Len(t, got, 1)
	assert.Equal(t, "r-2", got[0].RequestID)

	// An empty decision filter is no filter at all.
	got, err = s.QueryUsageRecords(ctx, UsageQuery{DecisionIDs: []string{}})
	require.NoError(t, err, "QueryUsageRecords")
	assert.Len(t, got, 3)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{DecisionIDs: []string{"dec-2"}})
	require.NoError(t, err, "QueryUsageRecords")
	assert.Len(t, got, 2)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{DecisionIDs: []string{"dec-1", "dec-2"}})
	require.NoError(t, err, "QueryUsageRecords")
	assert.Len(t, got, 3)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{DecisionIDs: []string{"dec-none"}})
	require.NoError(t, err, "QueryUsageRecords")
	assert.Empty(t, got)

	// The window bounds are inclusive and a zero bound is open.
	got, err = s.QueryUsageRecords(ctx, UsageQuery{Since: observed.Add(time.Minute), Until: observed.Add(time.Minute)})
	require.NoError(t, err, "QueryUsageRecords")
	require.Len(t, got, 1)
	assert.Equal(t, "r-2", got[0].RequestID)

	// The limit bounds the window; zero means the default, which is more than
	// these three events.
	got, err = s.QueryUsageRecords(ctx, UsageQuery{Limit: 1})
	require.NoError(t, err, "QueryUsageRecords")
	require.Len(t, got, 1)
	assert.Equal(t, "r-3", got[0].RequestID)

	got, err = s.QueryUsageRecords(ctx, UsageQuery{Limit: 0})
	require.NoError(t, err, "QueryUsageRecords")
	assert.Len(t, got, 3)
}

// A keyset cursor must compare in the same fixed-width timestamp form the
// usage columns store. Otherwise RFC 3339Nano's shortened fractional part makes
// rows with the same observation time look newer than the cursor and drops them.
func TestUsagePageCursorUsesStoredTimestampFormat(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	records := []UsageRecord{
		{RequestID: "same-1", Attempt: 1, Provider: "p", Source: "agent", Outcome: OutcomeSuccess, ObservedAt: base},
		{RequestID: "same-2", Attempt: 1, Provider: "p", Source: "agent", Outcome: OutcomeSuccess, ObservedAt: base},
		{RequestID: "same-3", Attempt: 1, Provider: "p", Source: "agent", Outcome: OutcomeSuccess, ObservedAt: base},
		{RequestID: "fraction-1", Attempt: 1, Provider: "p", Source: "agent", Outcome: OutcomeSuccess, ObservedAt: base.Add(123 * time.Millisecond)},
		{RequestID: "fraction-2", Attempt: 1, Provider: "p", Source: "agent", Outcome: OutcomeSuccess, ObservedAt: base.Add(123*time.Millisecond + 456*time.Nanosecond)},
	}
	for _, rec := range records {
		require.NoError(t, s.SaveUsageRecord(ctx, rec), "SaveUsageRecord %s", rec.RequestID)
	}

	type cursor struct {
		observedAt time.Time
		id         int64
	}
	var (
		seen  []string
		after *cursor
	)
	for {
		q := UsageQuery{Limit: 1}
		if after != nil {
			q.CursorObservedAt = after.observedAt
			q.CursorID = after.id
			q.HasCursor = true
		}
		page, err := s.QueryUsagePage(ctx, q)
		require.NoError(t, err, "QueryUsagePage")
		require.LessOrEqual(t, len(page.Records), 1)
		if len(page.Records) == 0 {
			assert.False(t, page.HasMore)
			break
		}
		last := page.Records[len(page.Records)-1]
		seen = append(seen, last.RequestID)
		after = &cursor{observedAt: last.ObservedAt, id: last.ID}
		if !page.HasMore {
			break
		}
	}

	assert.Equal(t, []string{"fraction-2", "fraction-1", "same-3", "same-2", "same-1"}, seen,
		"each row must appear once in deterministic order")
}

// The page read uses an internal lookahead row for has-more detection without
// exposing an overfetch flag on UsageQuery.
func TestUsagePageUsesLookaheadWithoutReturningIt(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	for i := range 3 {
		require.NoError(t, s.SaveUsageRecord(ctx, UsageRecord{
			RequestID: "r-" + string(rune('a'+i)), Attempt: 1, Provider: "p", Source: "agent",
			Outcome: OutcomeSuccess, ObservedAt: base.Add(time.Duration(i) * time.Second),
		}), "SaveUsageRecord")
	}

	page, err := s.QueryUsagePage(ctx, UsageQuery{Limit: 2})
	require.NoError(t, err, "QueryUsagePage")
	assert.Len(t, page.Records, 2, "the lookahead row was returned")
	assert.True(t, page.HasMore, "hasMore")

	page, err = s.QueryUsagePage(ctx, UsageQuery{Limit: 3})
	require.NoError(t, err, "QueryUsagePage")
	assert.Len(t, page.Records, 3)
	assert.False(t, page.HasMore, "hasMore")
}
