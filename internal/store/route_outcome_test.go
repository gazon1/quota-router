package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func outcomeFixture() RouteOutcome {
	now := time.Now().UTC()
	return RouteOutcome{
		Decision: RoutingDecisionRecord{
			DecisionID:    "d-1",
			PolicyVersion: "1",
			SessionID:     "s1",
			SelectedAlias: "cc-coding",
			Payload:       `{"x":1}`,
			CreatedAt:     now,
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

// A failure of the last write of the outcome rolls back the earlier ones: no
// audit row and no pin survive a decision that could not be committed.
func TestCommitRouteOutcomeIsAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atomic.db")
	s, err := Open(Config{Path: path, BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Migrate(context.Background()))
	ctx := context.Background()

	// A second connection to the same file drops controller_state, so the alias
	// write at the end of the transaction fails after the decision and the pin
	// were already written inside it.
	other, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer other.Close()
	_, err = other.Exec("DROP TABLE controller_state")
	require.NoError(t, err)

	require.Error(t, s.CommitRouteOutcome(ctx, outcomeFixture()))

	decisions, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, decisions, "the decision of a rolled-back outcome must not persist")

	_, ok, err := s.SessionAffinity(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok, "no pin may survive a rolled-back outcome")
}
