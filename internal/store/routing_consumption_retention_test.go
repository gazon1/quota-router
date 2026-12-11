package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The record of a consumed decision is time-bounded with the decision it
// protects: an expired record goes with a cleanup run, and the durable
// decision history stays.
func TestExpiredConsumptionsArePruned(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	_, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	require.NoError(t, err, "ConsumeRoutingDecision")

	deleted, err := s.Prune(ctx, Retention{}, now.Add(2*time.Hour))
	require.NoError(t, err, "Prune")
	assert.EqualValues(t, 1, deleted["routing_decision_consumptions"], "the expired record was not pruned")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "the expired record is still there")

	// The decision history is not touched by the cleanup.
	records, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "LatestRoutingDecisions")
	assert.NotEmpty(t, records, "the decision history was pruned")
}
