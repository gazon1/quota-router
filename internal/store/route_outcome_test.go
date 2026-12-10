package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func outcomeFixture() RouteOutcome {
	now := time.Now().UTC()
	return RouteOutcome{
		Decision: RoutingDecisionRecord{
			DecisionID:         "d-1",
			PolicyVersion:      "1",
			SessionID:          "s1",
			SelectedAlias:      "cc-coding",
			SelectedDeployment: "commandcode/glyph:free",
			Payload:            `{"x":1}`,
			CreatedAt:          now,
		},
		Affinity: &SessionAffinity{
			SessionID: "s1", Alias: "cc-coding",
			CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour),
		},
		Performance: &PerformanceSessionState{
			SessionID: "s1", Route: "cc-coding", UpdatedAt: now,
		},
		AliasState:     `{"version":1}`,
		AliasUpdatedAt: now,
	}
}

// The four writes of one routing outcome land together.
func TestCommitRouteOutcomeWritesEverything(t *testing.T) {
	s, _ := openMigrated(t)
	ctx := context.Background()
	o := outcomeFixture()
	require.NoError(t, s.CommitRouteOutcome(ctx, o))

	decisions, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	assert.Len(t, decisions, 1)
	assert.Equal(t, "commandcode/glyph:free", decisions[0].SelectedDeployment)

	rec, ok, err := s.RoutingDecisionForSession(ctx, "d-1", "s1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, decisions[0].ID, rec.ID)
	assert.Equal(t, "commandcode/glyph:free", rec.SelectedDeployment)
	_, ok, err = s.RoutingDecisionForSession(ctx, "d-1", "other-session")
	require.NoError(t, err)
	assert.False(t, ok, "a decision id was readable through another session")

	pin, ok, err := s.SessionAffinity(ctx, "s1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "cc-coding", pin.Alias)

	perf, ok, err := s.PerformanceSession(ctx, "s1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "cc-coding", perf.Route)

	raw, ok, err := s.ControllerState(ctx, "alias_state")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, `{"version":1}`, raw)
}

// A failure inside the outcome rolls back every part of it: none of the four
// writes survives. The failure is a candidate row that violates its CHECK
// constraint, which the transaction hits after the decision row was inserted.
func TestCommitRouteOutcomeIsAtomic(t *testing.T) {
	s, _ := openMigrated(t)
	ctx := context.Background()

	bad := outcomeFixture()
	bad.Decision.Candidates = []RoutingDecisionCandidate{{Ordinal: 0, Alias: "x", Provider: "y", ReasonCode: "z"}}
	require.Error(t, s.CommitRouteOutcome(ctx, bad), "an unwritable candidate must fail the transaction")

	decisions, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, decisions, "the decision of a rolled-back outcome must not persist")

	_, ok, err := s.SessionAffinity(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok, "the pin of a rolled-back outcome must not persist")

	_, ok, err = s.PerformanceSession(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok, "the hysteresis of a rolled-back outcome must not persist")

	raw, ok, err := s.ControllerState(ctx, "alias_state")
	require.NoError(t, err)
	assert.False(t, ok, "the alias state of a rolled-back outcome must not persist")
	assert.Empty(t, raw)
}
