package store

import (
	"context"
	"database/sql/driver"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite"
)

// pruneGate lets a test hold a cleanup inside one of its batches, so the test
// can look at the database while the cleanup is still running. The gate waits
// on the row it is given; the row ids are chosen so the wait happens in the
// last batch.
var pruneGate struct {
	blockID atomic.Int64
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func init() {
	// The driver's function registry is global and one-shot, so the gate is
	// registered once, before any connection exists.
	_ = sqlite3.RegisterDeterministicScalarFunction("prune_gate", 1,
		func(_ *sqlite3.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) != 1 {
				return nil, nil
			}
			id, ok := args[0].(int64)
			if !ok {
				return nil, nil
			}
			if pruneGate.blockID.Load() == id {
				pruneGate.once.Do(func() { close(pruneGate.reached) })
				<-pruneGate.release
			}
			return int64(1), nil
		})
}

// Cleanup that batches its deletes inside one transaction holds the write lock
// for the whole run, so an incoming report waits for all of it. Each batch is
// its own transaction instead, so the lock is released between batches: the
// rows deleted so far are visible while the cleanup is still running, and a
// report that arrives meanwhile is stored instead of queued behind it.
func TestPruneReleasesTheWriteLockBetweenBatches(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	// One row per batch, so the cleanup is a run of small transactions.
	restore := pruneBatch
	pruneBatch = 1
	maxBatches := maxPruneBatches
	maxPruneBatches = 10
	t.Cleanup(func() { pruneBatch = restore; maxPruneBatches = maxBatches })

	old := time.Now().UTC().Add(-48 * time.Hour)
	const rows = 5
	for i := 0; i < rows; i++ {
		if err := s.SaveUsageRecord(ctx, UsageRecord{
			RequestID: "req-" + string(rune('a'+i)), Provider: "minimax", Source: "agent",
			Outcome: OutcomeSuccess, ObservedAt: old,
		}); err != nil {
			t.Fatalf("SaveUsageRecord: %v", err)
		}
	}
	var gated int64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM usage_records`).Scan(&gated); err != nil {
		t.Fatalf("read the last row id: %v", err)
	}
	// A trigger calls the gate on every delete, so the cleanup waits inside the
	// batch that removes the gated row.
	if _, err := s.db.ExecContext(ctx, `
		CREATE TRIGGER usage_prune_gate BEFORE DELETE ON usage_records
		BEGIN
			SELECT prune_gate(OLD.id);
		END`); err != nil {
		t.Fatalf("create the gate trigger: %v", err)
	}
	pruneGate.reached = make(chan struct{})
	pruneGate.release = make(chan struct{})
	pruneGate.once = sync.Once{}
	pruneGate.blockID.Store(gated)

	done := make(chan error, 1)
	go func() {
		_, err := s.Prune(ctx, Retention{UsageRecords: 24 * time.Hour}, time.Now())
		done <- err
	}()

	// The cleanup waits inside its last batch.
	select {
	case <-pruneGate.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the cleanup never reached the gated row")
	}

	// The batches before it are committed: another connection sees them, even
	// though the cleanup is still running. One transaction for the whole run
	// would still hide all of them.
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_records`).Scan(&left); err != nil {
		t.Fatalf("count the rows: %v", err)
	}
	if left == rows {
		t.Fatalf("rows = %d, want the finished batches to be visible while the cleanup runs", left)
	}
	var stillThere int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_records WHERE id = ?`, gated).Scan(&stillThere); err != nil {
		t.Fatalf("count the gated row: %v", err)
	}
	if stillThere != 1 {
		t.Fatal("the gated row is gone: the cleanup was not held where the test wanted it")
	}

	// A report that arrives while the cleanup runs is stored, not refused.
	report := make(chan error, 1)
	go func() {
		report <- s.SaveUsageRecord(ctx, UsageRecord{
			RequestID: "req-concurrent", Provider: "minimax", Source: "agent",
			Outcome: OutcomeSuccess, ObservedAt: time.Now(),
		})
	}()

	close(pruneGate.release)
	if err := <-done; err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if err := <-report; err != nil {
		t.Fatalf("the concurrent report was refused: %v", err)
	}
	events, err := s.QueryUsageRecords(ctx, UsageQuery{Provider: "minimax"})
	if err != nil {
		t.Fatalf("QueryUsageRecords: %v", err)
	}
	if len(events) != 1 || events[0].RequestID != "req-concurrent" {
		t.Fatalf("events = %+v, want the concurrent report kept", events)
	}
}
