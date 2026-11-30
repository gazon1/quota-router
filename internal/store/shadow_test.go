package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shadowRecord(id string, at time.Time) ShadowDecisionRecord {
	snapshot := at
	return ShadowDecisionRecord{
		ShadowID:          "shadow-" + id,
		DecisionID:        id,
		SessionID:         "s1",
		PolicyVersion:     "routing.v1",
		ConfigFingerprint: "fingerprint",
		TaskClass:         "coding",
		RequestedAlias:    "cc-coding",
		SuggestedAlias:    "cc-coding",
		SuggestedProvider: "commandcode",
		LiveAlias:         "cc-coding",
		LiveProvider:      "commandcode",
		ReasonCode:        "selected_by_preference",
		Reason:            "selected by preference",
		Status:            ShadowStatusOK,
		SnapshotAt:        &snapshot,
		Payload:           `{"decision_id":"` + id + `"}`,
		CreatedAt:         at,
	}
}

// A shadow evaluation is stored in its own table, apart from the live
// decisions, and reads back as it was written.
func TestShadowDecisionIsStoredApartFromLiveDecisions(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-1", now)), "SaveShadowDecision")

	var decisions, shadows int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM shadow_decisions").Scan(&shadows), "count shadows")
	assert.Equal(t, 0, decisions, "a shadow evaluation was stored as a live decision")
	assert.Equal(t, 1, shadows)

	records, err := s.ShadowDecisions(ctx, time.Time{}, time.Time{}, 10)
	require.NoError(t, err, "ShadowDecisions")
	require.Len(t, records, 1)
	rec := records[0]
	assert.Equal(t, "shadow-dec-1", rec.ShadowID)
	assert.Equal(t, "dec-1", rec.DecisionID)
	assert.Equal(t, "cc-coding", rec.SuggestedAlias)
	assert.Equal(t, ShadowStatusOK, rec.Status)
	require.NotNil(t, rec.SnapshotAt)
	assert.Equal(t, now.UTC().Format(time.RFC3339Nano)[:19], rec.SnapshotAt.Format(time.RFC3339)[:19])
}

// The record says whether the request named its own route, and the marker is
// a column of its own: it reads back even when the payload cannot be decoded.
func TestShadowDecisionKeepsTheOverrideMarker(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	rec := shadowRecord("dec-1", now)
	rec.OverrideRequested = true
	rec.Payload = `{"decision_id": "dec-1"`
	require.NoError(t, s.SaveShadowDecision(ctx, rec), "SaveShadowDecision")

	records, err := s.ShadowDecisions(ctx, time.Time{}, time.Time{}, 10)
	require.NoError(t, err, "ShadowDecisions")
	require.Len(t, records, 1)
	assert.True(t, records[0].OverrideRequested, "the record lost the marker that the request named its route")
	assert.Equal(t, `{"decision_id": "dec-1"`, records[0].Payload, "the payload was changed")
}

// A repeated evaluation of the same decision is ignored rather than counted
// twice.
func TestShadowDecisionIsNotStoredTwice(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-1", now)), "SaveShadowDecision")
	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-1", now)), "SaveShadowDecision again")

	records, err := s.ShadowDecisions(ctx, time.Time{}, time.Time{}, 10)
	require.NoError(t, err, "ShadowDecisions")
	assert.Len(t, records, 1)
}

// An unavailable evaluation carries no suggestion: a guess without a
// consistent snapshot must not reach the report.
func TestShadowDecisionRejectsAnUnavailableEvaluationWithASuggestion(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	rec := shadowRecord("dec-1", time.Now().UTC())
	rec.Status = ShadowStatusUnavailable
	rec.StatusReason = "routing state unavailable"
	rec.SuggestedAlias = "cc-coding"
	err := s.SaveShadowDecision(ctx, rec)
	require.Error(t, err, "an unavailable evaluation with a suggestion was stored")
}

// An evaluation that could not be made has no snapshot: it reads back without
// one, and it does not fail the reading of the whole window.
func TestShadowDecisionWithoutASnapshotIsReadBack(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	rec := shadowRecord("dec-1", now)
	rec.Status = ShadowStatusUnavailable
	rec.StatusReason = "routing state unavailable"
	rec.SuggestedAlias = ""
	rec.SuggestedProvider = ""
	rec.SnapshotAt = nil
	require.NoError(t, s.SaveShadowDecision(ctx, rec), "SaveShadowDecision")

	records, err := s.ShadowDecisions(ctx, time.Time{}, time.Time{}, 10)
	require.NoError(t, err, "ShadowDecisions")
	require.Len(t, records, 1)
	assert.Nil(t, records[0].SnapshotAt, "the evaluation claims a snapshot it does not have")
	assert.Equal(t, ShadowStatusUnavailable, records[0].Status)
}

// Retention prunes the shadow evaluations with the routing decisions they
// belong to.
func TestShadowDecisionsArePrunedWithTheRoutingDecisions(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-old", now.Add(-48*time.Hour))), "SaveShadowDecision old")
	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-new", now)), "SaveShadowDecision new")

	deleted, err := s.Prune(ctx, Retention{RoutingDecisions: 24 * time.Hour}, now)
	require.NoError(t, err, "Prune")
	assert.Equal(t, int64(1), deleted["shadow_decisions"])

	var shadows int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM shadow_decisions").Scan(&shadows), "count shadows")
	assert.Equal(t, 1, shadows, "the fresh evaluation was pruned")
}

// The report reads a bounded window: an evaluation outside it is not returned.
func TestShadowDecisionsRespectTheWindow(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-old", now.Add(-48*time.Hour))), "SaveShadowDecision old")
	require.NoError(t, s.SaveShadowDecision(ctx, shadowRecord("dec-new", now)), "SaveShadowDecision new")

	records, err := s.ShadowDecisions(ctx, now.Add(-time.Hour), now.Add(time.Hour), 10)
	require.NoError(t, err, "ShadowDecisions")
	require.Len(t, records, 1)
	assert.Equal(t, "dec-new", records[0].DecisionID)
}
