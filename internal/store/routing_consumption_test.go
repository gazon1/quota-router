package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The consumption of a decision is recorded once and only once: the decision
// id is the primary key of the record, so the second consumption of the same
// decision is refused and leaves the record alone.
func TestConsumeRoutingDecisionIsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	consumption, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	require.NoError(t, err, "ConsumeRoutingDecision")
	assert.Equal(t, "dec-1", consumption.DecisionID)
	assert.Equal(t, "sess-1", consumption.SessionID)
	assert.Equal(t, "cc-coding", consumption.SelectedAlias)
	assert.Equal(t, "commandcode", consumption.SelectedProvider)
	assert.True(t, consumption.ExpiresAt.After(consumption.ConsumedAt), "the consumption expires with the decision")

	_, err = s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	assert.ErrorIs(t, err, ErrDecisionConsumed, "a second consumption was not refused")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 1, count, "the refused consumption wrote a second record")
}

// A decision that does not exist cannot be consumed, and neither can a
// decision of another session: the caller learns nothing about it.
func TestConsumeRoutingDecisionRefusesAnUnknownDecision(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	_, err := s.ConsumeRoutingDecision(ctx, "dec-unknown", "sess-1", time.Hour)
	assert.ErrorIs(t, err, ErrDecisionNotFound, "an unknown decision was consumed")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a refused consumption wrote a record")
}

// The session is part of the lookup: a decision of another session reads
// exactly like an unknown decision.
func TestConsumeRoutingDecisionRefusesAnotherSession(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	_, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-2", time.Hour)
	assert.ErrorIs(t, err, ErrDecisionNotFound, "a decision of another session was consumed")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a refused consumption wrote a record")

	// The decision is still consumable by the session that owns it.
	_, err = s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	assert.NoError(t, err, "the refused consumption burned the decision")
}

// A stale decision cannot be consumed at all, and the refusal does not write
// a record: a decision nobody may use stays unused.
func TestConsumeRoutingDecisionRefusesAStaleDecision(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	old := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(old, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	_, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Minute)
	assert.ErrorIs(t, err, ErrDecisionStale, "a stale decision was consumed")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a refused consumption wrote a record")
}

// A decision stamped in the future is not fresh, it is unknown. The age of
// such a decision is negative, so a check that only compares the age with
// the window would accept it: the consumption endpoint has to refuse it on
// its own, and the refusal writes no record.
func TestConsumeRoutingDecisionRefusesAFutureDecision(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	future := time.Now().UTC().Add(time.Hour)
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(future, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	_, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	assert.ErrorIs(t, err, ErrDecisionStale, "a decision of the future was consumed")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a refused consumption wrote a record")
}

// A decision that names an alias but no deployment identity cannot be
// enforced by the gateway, so it is not consumed: consuming it would burn a
// decision nobody could use.
func TestConsumeRoutingDecisionRefusesADecisionWithoutADeployment(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	rec := decisionRecord(now, candidate("cc-coding", "commandcode", 1))
	rec.DecisionID = "dec-legacy"
	rec.SelectedDeployment = ""
	require.NoError(t, s.SaveRoutingDecision(ctx, rec), "SaveRoutingDecision")

	_, err := s.ConsumeRoutingDecision(ctx, "dec-legacy", "sess-1", time.Hour)
	assert.ErrorIs(t, err, ErrDecisionNoDeployment, "a decision without a deployment was consumed")

	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a refused consumption wrote a record")
}

// One decision serves one dispatch: of many callers that present the same
// decision at the same time, exactly one wins and the others are refused.
func TestConsumeRoutingDecisionHasOneWinnerUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	const callers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
		losers  int
	)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners++
			case assert.ErrorIs(t, err, ErrDecisionConsumed):
				losers++
			default:
				t.Errorf("consume failed with %v", err)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, winners, "the decision was consumed more than once")
	assert.Equal(t, callers-1, losers, "a losing caller was not refused")
	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 1, count, "the concurrent consumption wrote more than one record")
}

// The guarantee is the database's, not the process's: two controllers on one
// database file share it, so a restarted or replicated gateway cannot consume
// a decision a second time.
func TestConsumeRoutingDecisionHasOneWinnerAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	s, path := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	other, err := Open(Config{Path: filepath.Clean(path), BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err, "open the second controller on the same database")
	t.Cleanup(func() { other.Close() })

	stores := []*Store{s, other}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
	)
	for i := 0; i < len(stores); i++ {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			_, err := store.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners++
				return
			}
			assert.ErrorIs(t, err, ErrDecisionConsumed, "the losing caller was refused for the wrong reason")
		}(stores[i])
	}
	wg.Wait()

	assert.Equal(t, 1, winners, "the decision was consumed by more than one controller")
	count, err := s.RoutingDecisionConsumptionCount(ctx)
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 1, count, "the consumption wrote more than one record")
}

// The consumption record is readable on its own: it is the durable proof that
// a decision was used.
func TestRoutingDecisionConsumptionIsReadable(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, decisionRecord(now, candidate("cc-coding", "commandcode", 1))), "SaveRoutingDecision")

	_, ok, err := s.RoutingDecisionConsumption(ctx, "dec-1")
	require.NoError(t, err, "RoutingDecisionConsumption")
	assert.False(t, ok, "an unconsumed decision reads as consumed")

	_, err = s.ConsumeRoutingDecision(ctx, "dec-1", "sess-1", time.Hour)
	require.NoError(t, err, "ConsumeRoutingDecision")

	record, ok, err := s.RoutingDecisionConsumption(ctx, "dec-1")
	require.NoError(t, err, "RoutingDecisionConsumption")
	require.True(t, ok, "the consumption record is not readable")
	assert.Equal(t, "dec-1", record.DecisionID)
	assert.Equal(t, "sess-1", record.SessionID)
}
