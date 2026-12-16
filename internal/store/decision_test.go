package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decisionRecord builds a decision with the given candidates.
func decisionRecord(now time.Time, candidates ...RoutingDecisionCandidate) RoutingDecisionRecord {
	return RoutingDecisionRecord{
		DecisionID:         "dec-1",
		PolicyVersion:      "routing.v1",
		SessionID:          "sess-1",
		TaskClass:          "coding",
		RequestedAlias:     "mm-general",
		RequestedProvider:  "minimax",
		SelectedAlias:      "cc-coding",
		SelectedProvider:   "commandcode",
		SelectedDeployment: "commandcode/glyph:free",
		SelectedReasonCode: "selected_by_preference",
		SelectedReason:     "highest configured priority",
		Payload:            `{"selected_alias":"cc-coding"}`,
		Candidates:         candidates,
		CreatedAt:          now,
	}
}

func candidate(alias, provider string, ordinal int) RoutingDecisionCandidate {
	return RoutingDecisionCandidate{
		Ordinal:    ordinal,
		Alias:      alias,
		Provider:   provider,
		Selected:   alias == "cc-coding",
		Eligible:   true,
		ReasonCode: "eligible_not_selected",
	}
}

// A decision and its candidates are written in one transaction: a candidate
// write that fails must leave no decision behind, so history can never contain
// a decision whose candidate set is half written.
func TestDecisionAndCandidatesAreOneTransaction(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	// The duplicate ordinal violates the storage invariant the Go validation
	// does not pre-empt.
	rec := decisionRecord(now,
		candidate("cc-coding", "commandcode", 1),
		candidate("cc-fast", "commandcode", 1),
	)
	require.Error(t, s.SaveRoutingDecision(ctx, rec), "a duplicate ordinal must fail the write")

	var decisions, candidates int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decision_candidates").Scan(&candidates), "count candidates")
	assert.Equal(t, 0, decisions, "the failed write left no decision row")
	assert.Equal(t, 0, candidates, "the failed write left no candidate row")
}

// The read path returns the candidates of a decision, in evaluation order.
func TestDecisionReadPathReturnsCandidates(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	rec := decisionRecord(now,
		candidate("cc-coding", "commandcode", 1),
		candidate("cc-fast", "commandcode", 2),
		candidate("mm-general", "minimax", 3),
	)
	require.NoError(t, s.SaveRoutingDecision(ctx, rec), "SaveRoutingDecision")

	recs, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "LatestRoutingDecisions")
	require.Len(t, recs, 1)
	assert.Equal(t, "dec-1", recs[0].DecisionID)
	assert.Equal(t, "coding", recs[0].TaskClass)
	assert.Equal(t, "selected_by_preference", recs[0].SelectedReasonCode)
	assert.Equal(t, "mm-general", recs[0].RequestedAlias)
	require.Len(t, recs[0].Candidates, 3)
	assert.Equal(t, "cc-coding", recs[0].Candidates[0].Alias)
	assert.Equal(t, 3, recs[0].Candidates[2].Ordinal)
	assert.True(t, recs[0].Candidates[0].Selected)
	assert.False(t, recs[0].Candidates[1].Selected)
}

// The candidate rows carry the observations the decision acted on, and a value
// that was not observed stays NULL instead of becoming zero or healthy.
func TestDecisionCandidatesKeepUnobservedValuesNull(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	c := candidate("mm-general", "minimax", 1)
	c.QuotaState = "UNKNOWN"
	c.QuotaUnknownReason = "TRANSIENT_FETCH_FAILURE"
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, c)), "SaveRoutingDecision")

	var quotaObserved, quotaReset, healthObserved, cooldown *string
	require.NoError(t, s.db.QueryRow(
		`SELECT quota_observed_at, quota_reset_at, health_observed_at, cooldown_until
		 FROM routing_decision_candidates WHERE alias = 'mm-general'`).
		Scan(&quotaObserved, &quotaReset, &healthObserved, &cooldown), "read")
	assert.Nil(t, quotaObserved, "an unobserved quota time must stay NULL")
	assert.Nil(t, quotaReset)
	assert.Nil(t, healthObserved)
	assert.Nil(t, cooldown)

	var state, reason string
	require.NoError(t, s.db.QueryRow(
		`SELECT quota_state, quota_unknown_reason FROM routing_decision_candidates WHERE alias = 'mm-general'`).
		Scan(&state, &reason), "read")
	assert.Equal(t, "UNKNOWN", state)
	assert.Equal(t, "TRANSIENT_FETCH_FAILURE", reason)
}

// Retention prunes decisions, and the candidates go with them: a candidate row
// must never outlive the decision it belongs to.
func TestDecisionRetentionPrunesCandidatesToo(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	old := decisionRecord(now.Add(-48*time.Hour), candidate("cc-coding", "commandcode", 1))
	old.DecisionID = "dec-old"
	require.NoError(t, s.SaveRoutingDecision(ctx, old), "SaveRoutingDecision old")

	fresh := decisionRecord(now, candidate("cc-coding", "commandcode", 1))
	fresh.DecisionID = "dec-new"
	require.NoError(t, s.SaveRoutingDecision(ctx, fresh), "SaveRoutingDecision fresh")

	deleted, err := s.Prune(ctx, Retention{RoutingDecisions: 24 * time.Hour}, now)
	require.NoError(t, err, "Prune")
	assert.Equal(t, int64(1), deleted["routing_decisions"])

	var decisions, candidates int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decision_candidates").Scan(&candidates), "count candidates")
	assert.Equal(t, 1, decisions, "the fresh decision survives")
	assert.Equal(t, 1, candidates, "the pruned decision's candidates went with it")
}

// The history survives a restart: a decision and its candidates are on disk, not
// in memory.
func TestDecisionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	s, path := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")
	s.Close()

	again, err := Open(Config{Path: path, BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err, "reopen")
	defer again.Close()
	require.NoError(t, again.Migrate(ctx), "Migrate after restart")

	recs, err := again.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "LatestRoutingDecisions")
	require.Len(t, recs, 1)
	require.Len(t, recs[0].Candidates, 1)
	assert.Equal(t, "cc-coding", recs[0].Candidates[0].Alias)
}

// The redaction boundary: a candidate reason that looks like a credential is
// refused, and nothing is written.
func TestDecisionRefusesCredentialLookingReason(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	c := candidate("cc-coding", "commandcode", 1)
	c.Reason = "provider rejected Authorization: Bearer sk-secret"
	require.Error(t, s.SaveRoutingDecision(ctx, decisionRecord(now, c)), "a credential-looking reason must be refused")

	var decisions, candidates int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decision_candidates").Scan(&candidates), "count candidates")
	assert.Equal(t, 0, decisions)
	assert.Equal(t, 0, candidates)
}

// The outcome of an attempt correlates with the decision that routed it. The
// outcome itself lives in the usage contract, so the decision history does not
// keep a second copy of it: the usage row names the decision, and the decision
// row stays the single record of why the route was chosen.
func TestOutcomeCorrelatesWithTheDecisionItWasRoutedBy(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")
	require.NoError(t, s.SaveUsageRecord(ctx, UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "commandcode", Source: "agent",
		Outcome: OutcomeFailedBeforeFirstToken, ErrorClass: ErrorTimeout,
		LatencyMS: int64Ptr(4200), DecisionID: "dec-1", ObservedAt: now,
	}), "SaveUsageRecord")

	var outcome, errClass, decisionID string
	var latency *int64
	require.NoError(t, s.db.QueryRow(
		`SELECT outcome, latency_ms, error_class, decision_id FROM usage_records WHERE request_id = 'req-1'`).
		Scan(&outcome, &latency, &errClass, &decisionID), "read")
	assert.Equal(t, "FAILED_BEFORE_FIRST_TOKEN", outcome)
	assert.Equal(t, "timeout", errClass)
	require.NotNil(t, latency)
	assert.Equal(t, int64(4200), *latency)
	assert.Equal(t, "dec-1", decisionID)

	// The reference is soft: a usage row may outlive the decision it names.
	_, pruneErr := s.Prune(ctx, Retention{RoutingDecisions: time.Nanosecond}, now.Add(time.Hour))
	require.NoError(t, pruneErr, "Prune")
	var decisions int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	assert.Equal(t, 0, decisions, "the decision was pruned")
	var usage int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM usage_records").Scan(&usage), "count usage")
	assert.Equal(t, 1, usage, "the outcome outlives the decision it references")
}

// A decision and its candidate set are one historical record. A prune running
// between the two reads must not be able to hand out a decision whose
// candidates are already gone.
func TestDecisionReadIsConsistentWithConcurrentPruning(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	stop := make(chan struct{})
	var churn sync.WaitGroup

	// Decisions keep arriving, so the table is never empty and the reader
	// always has something to read.
	churn.Add(1)
	go func() {
		defer churn.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			rec := decisionRecord(time.Now().UTC(),
				candidate("cc-coding", "commandcode", 1),
				candidate("cc-fast", "commandcode", 2),
			)
			rec.DecisionID = fmt.Sprintf("dec-%d", i)
			_ = s.SaveRoutingDecision(ctx, rec)
			time.Sleep(time.Millisecond)
		}
	}()

	// And they keep being pruned, so the decision a reader holds can disappear
	// while it reads.
	churn.Add(1)
	go func() {
		defer churn.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = s.Prune(ctx, Retention{RoutingDecisions: time.Millisecond}, time.Now().UTC())
			time.Sleep(time.Millisecond)
		}
	}()

	for i := 0; i < 200; i++ {
		recs, err := s.LatestRoutingDecisions(ctx, 20)
		require.NoError(t, err, "LatestRoutingDecisions")
		for _, rec := range recs {
			assert.Len(t, rec.Candidates, 2, "decision %s came back without its candidates", rec.DecisionID)
		}
	}
	close(stop)
	churn.Wait()
}

// A decision written before the candidate table existed has no candidate rows.
// It still reads: the history keeps the decisions that were made before the
// candidate set was stored.
func TestDecisionWithoutCandidatesStillReads(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	_, err := s.db.Exec(
		`INSERT INTO routing_decisions (decision_id, policy_version, session_id, selected_alias, selected_provider, payload, created_at)
		 VALUES ('dec-legacy', 'routing.v1', 's1', 'cc-coding', 'commandcode', '{}', '2026-01-01T00:00:00.000000000Z')`)
	require.NoError(t, err, "insert a decision without candidates")

	recs, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "LatestRoutingDecisions")
	require.Len(t, recs, 1)
	assert.Equal(t, "dec-legacy", recs[0].DecisionID)
	assert.Empty(t, recs[0].Candidates, "a legacy decision has no candidate rows")
}

// The downgrade drops the candidate set and the structured decision columns —
// the documented information loss — and keeps the decisions themselves.
func TestDecisionCandidateMigrationDownDropsTheCandidateSet(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	dir := t.TempDir()
	for _, f := range []string{
		"0001_persistence.sql",
		"0002_poll_state.sql",
		"0003_usage_attempts.sql",
		"0004_routing_decisions.sql",
		"0005_provider_cooldown.sql",
		"0006_session_affinity.sql",
		"0007_request_events.sql",
		"0008_routing_decision_candidates.sql",
		"0009_poll_cycle.sql",
		"0010_shadow_decisions.sql",
		"0011_performance_sessions.sql",
		"0012_shadow_override_marker.sql",
		"0013_routing_selected_deployment.sql",
		"0014_budget_admissions.sql",
		"0015_routing_decision_consumptions.sql",
		"0016_routing_decision_admission_claim.sql",
		"0017_usage_admission_attempt.sql",
		"0018_usage_admission_attempt_unique.sql",
		"0019_model_discovery.sql",
		"0020_model_discovery_absence.sql",
	} {
		apply(t, dir, f, readMigration(t, f))
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, os.DirFS(dir),
		goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err, "NewProvider")
	_, err = provider.DownTo(ctx, 7)
	require.NoError(t, err, "DownTo")

	var tables int
	require.NoError(t, s.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='routing_decision_candidates'`).Scan(&tables),
		"table check")
	assert.Equal(t, 0, tables, "the candidate table survives the downgrade")

	var columns int
	require.NoError(t, s.db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('routing_decisions') WHERE name IN ('requested_alias', 'requested_provider', 'selected_reason_code', 'selected_reason', 'affinity_expires_at', 'selected_deployment')`).Scan(&columns),
		"column check")
	assert.Equal(t, 0, columns, "the decision columns survive the downgrade")

	var decisions int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decisions").Scan(&decisions), "count decisions")
	assert.Equal(t, 1, decisions, "the decision itself survives the downgrade")
}

// The migration upgrades a database that already holds #12 data: the existing
// usage rows and decisions survive, and the new columns and table appear
// empty rather than fabricated.
func TestDecisionMigrationUpgradesExistingData(t *testing.T) {
	ctx := context.Background()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "old.db"), BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err, "Open")
	defer s.Close()

	upTo(t, ctx, s,
		"0001_persistence.sql",
		"0002_poll_state.sql",
		"0003_usage_attempts.sql",
		"0004_routing_decisions.sql",
		"0005_provider_cooldown.sql",
		"0006_session_affinity.sql",
	)
	_, err = s.db.Exec(
		`INSERT INTO usage_records (request_id, attempt, provider, provenance, source, outcome, observed_at)
		 VALUES ('old-1', 1, 'minimax', 'reported', 'agent', 'SUCCESS', '2026-01-01T00:00:00.000000000Z')`)
	require.NoError(t, err, "insert pre-migration usage row")
	_, err = s.db.Exec(
		`INSERT INTO routing_decisions (decision_id, policy_version, session_id, selected_alias, selected_provider, payload, created_at)
		 VALUES ('dec-old', 'routing.v1', 's1', 'cc-coding', 'commandcode', '{}', '2026-01-01T00:00:00.000000000Z')`)
	require.NoError(t, err, "insert pre-migration decision row")

	upTo(t, ctx, s, "0007_request_events.sql", "0008_routing_decision_candidates.sql")

	var n int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM usage_records").Scan(&n), "count usage rows")
	assert.Equal(t, 1, n, "the existing usage row survived the upgrade")

	var latency *int64
	var errorClass *string
	require.NoError(t, s.db.QueryRow(
		`SELECT latency_ms, error_class FROM usage_records WHERE request_id = 'old-1'`).Scan(&latency, &errorClass), "read")
	assert.Nil(t, latency, "an upgraded row has no measured latency")
	assert.Nil(t, errorClass, "an upgraded row has no error class")

	var candidates int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM routing_decision_candidates").Scan(&candidates), "count candidates")
	assert.Equal(t, 0, candidates, "an old decision has no candidate rows")

	// The new decision columns exist and are NULL for the old row.
	var code, taskClass *string
	require.NoError(t, s.db.QueryRow(
		`SELECT selected_reason_code, task_class FROM routing_decisions WHERE decision_id = 'dec-old'`).Scan(&code, &taskClass), "read")
	assert.Nil(t, code)
	assert.Nil(t, taskClass)
}

func TestDecisionRoundTripEntitlementReasonCodes(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()

	c := candidate("mm-general", "minimax", 1)
	c.EliminatedStage = "entitlement"
	c.Eligible = false
	c.ReasonCode = "entitlement_denied"
	rec := decisionRecord(now, c)
	rec.Candidates[0].ReasonCode = "entitlement_denied"
	require.NoError(t, s.SaveRoutingDecision(ctx, rec), "SaveRoutingDecision")

	recs, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "LatestRoutingDecisions")
	require.Len(t, recs, 1)
	require.Len(t, recs[0].Candidates, 1)
	assert.Equal(t, "entitlement", recs[0].Candidates[0].EliminatedStage)
	assert.Equal(t, "entitlement_denied", recs[0].Candidates[0].ReasonCode)
	assert.False(t, recs[0].Candidates[0].Eligible)

	c2 := candidate("cc-fast", "commandcode", 1)
	c2.EliminatedStage = "entitlement"
	c2.Eligible = false
	c2.ReasonCode = "entitlement_unknown"
	rec2 := decisionRecord(now, c2)
	rec2.DecisionID = "dec-2"
	require.NoError(t, s.SaveRoutingDecision(ctx, rec2), "SaveRoutingDecision")
	recs2, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	// find dec-2
	found := false
	for _, r := range recs2 {
		if r.DecisionID == "dec-2" {
			found = true
			require.Len(t, r.Candidates, 1)
			assert.Equal(t, "entitlement_unknown", r.Candidates[0].ReasonCode)
			assert.False(t, r.Candidates[0].Eligible)
		}
	}
	assert.True(t, found)
}
