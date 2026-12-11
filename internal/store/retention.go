// Retention: the bounds that keep history from growing without limit, and the
// batched deletion that honours them.

package store

import (
	"context"
	"database/sql"
	"time"
)

// Retention bounds history. Zero disables pruning for that table. The latest row
// per provider (or overall, for usage) is always kept, so cleanup can never
// remove the state routing depends on.
type Retention struct {
	QuotaSnapshots   time.Duration
	ProviderHealth   time.Duration
	UsageRecords     time.Duration
	RoutingDecisions time.Duration
	// BudgetAdmissions bounds the admission ledger of the local daily
	// request budgets.
	BudgetAdmissions time.Duration
}

// maxUsageRetention is the hard upper bound on how long request/outcome events
// are kept. A configured age above it is clamped here, so storage stays bounded
// even when the configuration asks for more history than the controller holds.
const maxUsageRetention = 365 * 24 * time.Hour

// performanceSessionTTL is how long a performance hysteresis row survives
// without being touched. It bounds the table: a row nobody updated for a week
// describes a session nobody is using.
const performanceSessionTTL = 7 * 24 * time.Hour

// minBudgetRetention is the shortest age the admission ledger may be pruned
// to. A budget period is one local calendar day, which is 23 or 25 hours on a
// DST day, so an age below that could delete a record that still counts
// towards the running period. The bound is a floor, not a default: a longer
// configured age keeps more history.
const minBudgetRetention = 48 * time.Hour

// pruneBatch is how many rows one cleanup statement deletes, and
// maxPruneBatches bounds how many batches one run performs. Pruning in batches
// keeps each statement short: a cleanup that ran as one huge delete would hold
// the write lock long enough to make a request wait for it.
//
// Each batch is its own transaction, so the write lock is released between
// batches (see deleteBatched).
//
// They are variables so a test can lower the bound and observe it; the
// production values are the ones below.
var (
	pruneBatch      = 1000
	maxPruneBatches = 100
)

// Prune deletes rows older than the retention bounds, keeping the rows that
// matter even when they are older than the bound. It returns the deleted counts.
//
// The spared rows are the ones sparedPerProvider names: the newest observation
// per provider and the rows of the provider's highest committed cycle. An
// out-of-order write, or a provider that answers with a cached observation,
// cannot make cleanup delete the state routing depends on.
//
// The small tables are pruned in one transaction, because the rows that are
// spared and the rows that go are decided together. The high-volume tables are
// pruned in bounded batches, each in its own transaction: SQLite holds the write
// lock until a transaction commits, so batches inside one transaction would
// hold it for the whole run and make incoming writes wait for it.
func (s *Store) Prune(ctx context.Context, r Retention, now time.Time) (deleted map[string]int64, err error) {
	deleted = map[string]int64{}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		// Expired affinity is not history kept by a retention bound: its own TTL
		// is what says it stopped meaning anything, so it goes regardless of the
		// configured ages. Readers already refuse it; this only stops the table
		// from growing with sessions nobody released. Reported only when rows
		// actually went, so a zero-retention run still reports nothing deleted.
		res, err := tx.ExecContext(ctx, `DELETE FROM session_affinity WHERE expires_at <= ?`, ts(now))
		if err != nil {
			return classify(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if n > 0 {
			deleted["session_affinity"] = n
		}

		// The performance hysteresis state belongs to a live session. A row
		// nobody touched for a week describes a session nobody is using, so it
		// goes with a fixed bound: it is not history, and no operator has to
		// configure its age.
		res, err = tx.ExecContext(ctx, `DELETE FROM performance_sessions WHERE updated_at < ?`, ts(now.Add(-performanceSessionTTL)))
		if err != nil {
			return classify(err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if n > 0 {
			deleted["performance_sessions"] = n
		}

		// The record of a consumed decision is time-bounded with the decision
		// it protects: a stale decision cannot be consumed at all, so the
		// record of its consumption stops meaning anything at the same moment.
		// The durable decision history is not touched by this.
		res, err = tx.ExecContext(ctx, `DELETE FROM routing_decision_consumptions WHERE expires_at <= ?`, ts(now))
		if err != nil {
			return classify(err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if n > 0 {
			deleted["routing_decision_consumptions"] = n
		}

		for _, p := range []struct {
			table string
			age   time.Duration
			stmt  string
		}{
			// quota_windows go with their snapshot through ON DELETE CASCADE.
			// The spared ids are materialized: inside a DELETE the window
			// function would otherwise be re-evaluated as rows disappear, and
			// a later row would take the top rank and be spared too.
			{"quota_snapshots", r.QuotaSnapshots,
				"WITH spared AS MATERIALIZED (" + sparedPerProvider("quota_snapshots") + ") " +
					"DELETE FROM quota_snapshots WHERE observed_at < ? AND id NOT IN (SELECT id FROM spared)"},
			{"provider_health", r.ProviderHealth,
				"WITH spared AS MATERIALIZED (" + sparedPerProvider("provider_health") + ") " +
					"DELETE FROM provider_health WHERE observed_at < ? AND id NOT IN (SELECT id FROM spared)"},
		} {
			if p.age <= 0 {
				continue
			}
			res, err := tx.ExecContext(ctx, p.stmt, ts(now.Add(-p.age)))
			if err != nil {
				return classify(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return classify(err)
			}
			deleted[p.table] = n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The two high-volume tables are pruned in bounded batches, and the
	// event table's age is clamped to the hard upper bound.
	if age := r.UsageRecords; age > 0 {
		if age > maxUsageRetention {
			age = maxUsageRetention
		}
		n, err := s.deleteBatched(ctx, "usage_records", "id", "observed_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["usage_records"] = n
		// The conflicts belong to the events: they go when the event they
		// are about is gone, not when the conflicting report ages out. A
		// conflict whose event survived stays readable, and a conflict
		// never outlives the observation it is about.
		n, err = s.deleteBatched(ctx, "usage_conflicts", "id",
			`NOT EXISTS (SELECT 1 FROM usage_records u
			            WHERE u.request_id = usage_conflicts.request_id
			              AND u.attempt = usage_conflicts.attempt)`)
		if err != nil {
			return nil, err
		}
		deleted["usage_conflicts"] = n
	}
	if age := r.RoutingDecisions; age > 0 {
		n, err := s.deleteBatched(ctx, "routing_decisions", "id", "created_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["routing_decisions"] = n
		// Shadow evaluations are routing history as well: they age out with
		// the decisions they belong to, so a report never mixes evaluations
		// of a configuration that is no longer stored.
		n, err = s.deleteBatched(ctx, "shadow_decisions", "id", "created_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["shadow_decisions"] = n
	}
	if age := r.BudgetAdmissions; age > 0 {
		if age < minBudgetRetention {
			age = minBudgetRetention
		}
		n, err := s.deleteBatched(ctx, "budget_admissions", "attempt_id", "admitted_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["budget_admissions"] = n
	}
	return deleted, nil
}

// deleteBatched removes the rows a predicate selects, at most pruneBatch rows
// per statement and maxPruneBatches statements per run. The run is bounded, so
// cleanup cannot grow without limit; whatever is left is removed by the next
// run.
//
// Every batch is its own transaction. SQLite holds the write lock until the
// transaction commits, so batches that shared one transaction would keep the
// lock for the whole run and make an incoming report wait for all of it; a
// transaction per batch releases the lock between batches, and a report that
// arrives meanwhile is stored instead of queued behind the whole cleanup.
func (s *Store) deleteBatched(ctx context.Context, table, key, where string, args ...any) (int64, error) {
	stmt := `DELETE FROM ` + table + ` WHERE ` + key + ` IN (SELECT ` + key + ` FROM ` + table + ` WHERE ` + where + ` LIMIT ?)`
	params := make([]any, 0, len(args)+1)
	params = append(params, args...)
	params = append(params, int64(pruneBatch))
	var total int64
	for i := 0; i < maxPruneBatches; i++ {
		var n int64
		err := s.tx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, stmt, params...)
			if err != nil {
				return classify(err)
			}
			n, err = res.RowsAffected()
			return classify(err)
		})
		if err != nil {
			return 0, err
		}
		total += n
		if n < int64(pruneBatch) {
			break
		}
	}
	return total, nil
}

// newestPerProvider is the one row per provider that the latest readers
// return: the newest observation, ties broken by the highest id. These readers
// are diagnostics about observations, so they order by observed_at even when a
// later cycle carries an earlier observation.
func newestPerProvider(table string) string {
	ranked := "(SELECT id, ROW_NUMBER() OVER (PARTITION BY provider ORDER BY observed_at DESC, id DESC) rn FROM " + table + ")"
	return "id IN (SELECT id FROM " + ranked + " WHERE rn = 1)"
}

// sparedPerProvider is the set of rows retention keeps whatever their age.
//
// Two of them can be the row that matters:
//
//   - the newest observation per provider, the row the latest readers return;
//   - the rows of the provider's highest committed cycle, because that cycle is
//     the one routing reads.
//
// The cycle is the unit of consistency: a provider that answers with a cached
// observation gets a later cycle whose observation is dated earlier, and a
// retention that spared only the newest observation would delete the snapshot
// of the cycle that is actually current. poll_state still points at that
// cycle, so PollCycles would find no snapshot for it and drop the provider
// from routing for no reason. Both rows are spared, so pruning can never
// delete what routing depends on.
func sparedPerProvider(table string) string {
	ranked := "(SELECT id, ROW_NUMBER() OVER (PARTITION BY provider ORDER BY observed_at DESC, id DESC) rn FROM " + table + ")"
	return "SELECT id FROM " + ranked + " WHERE rn = 1" +
		" UNION SELECT id FROM " + table +
		" WHERE poll_cycle_id IS NOT NULL AND poll_cycle_id = (SELECT MAX(c.poll_cycle_id) FROM " + table +
		" c WHERE c.provider = " + table + ".provider)"
}
