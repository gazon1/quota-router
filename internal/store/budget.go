// The admission ledger of the local daily request budgets.
//
// The ledger is durable and authoritative for a cap: the admission record is
// written before the upstream call, and it is never removed because the
// attempt afterwards failed, was cancelled or had an unknown outcome. The
// budget therefore counts successfully admitted attempts, not provider
// calls: a caller that cannot complete its pre-dispatch transition (for
// example, cannot durably arm its usage reservation) still leaves the
// admitted attempt charged. A caller that needs a different policy must not
// treat a successful admission as provisional.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sqlite3 "modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/settings"
)

// The store is the ledger the budget service counts against.
var _ budget.Ledger = (*Store)(nil)

// ErrAttemptAdmitted reports an attempt identity that was already charged.
// One attempt identity consumes at most one slot: a redelivery is refused
// instead of charging a second slot.
var ErrAttemptAdmitted = errors.New("budget: attempt already admitted")

// Admit charges one attempt to the current period, if every applicable cap
// has capacity.
//
// The check and the insert happen in one transaction, and the connection
// starts it with BEGIN IMMEDIATE (the _txlock=immediate DSN parameter), so the
// write lock is taken before the count is read. Concurrent requests — in this
// process and in another controller process on the same database file — are
// therefore serialized: no two admissions can read the same count and both
// admit.
//
// A failure is a failure: the transaction is rolled back and the attempt is
// not admitted. A count that cannot be verified is not capacity.
func (s *Store) Admit(ctx context.Context, a budget.Admission) (budget.Result, error) {
	// The admission is checked before anything is read or written: a broken
	// admission would be counted in the wrong period or under the wrong
	// identity, and the caller would never learn about it.
	if err := a.Validate(); err != nil {
		return budget.Result{}, fmt.Errorf("admit budget attempt: %w", err)
	}
	var result budget.Result
	err := s.tx(ctx, func(tx *sql.Tx) error {
		charged, err := attemptCharged(ctx, tx, a.AttemptID)
		if err != nil {
			return err
		}
		if charged {
			return ErrAttemptAdmitted
		}
		providerCount, err := countAdmissions(ctx, tx, a.Identity.Provider, "", a.Period)
		if err != nil {
			return err
		}
		modelCount, err := countAdmissions(ctx, tx, a.Identity.Provider, a.Identity.Model, a.Period)
		if err != nil {
			return err
		}
		result = budget.Decide(providerCount, modelCount, a.ProviderLimit, a.ModelLimit)
		if !result.Admitted {
			// The attempt did not get a slot, so it is not recorded: the ledger
			// holds admitted attempts, not refused ones.
			return nil
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO budget_admissions (attempt_id, provider, model, admitted_at) VALUES (?, ?, ?, ?)`,
			a.AttemptID, a.Identity.Provider, a.Identity.Model, ts(a.At))
		if isUniqueViolation(err) {
			return ErrAttemptAdmitted
		}
		return classify(err)
	})
	if err != nil {
		return budget.Result{}, fmt.Errorf("admit budget attempt: %w", err)
	}
	return result, nil
}

// Counts reports how many attempts the provider and the provider-and-model
// scopes have admitted in the period. The counts are the ledger's, read with
// the same period boundaries the admission uses.
func (s *Store) Counts(ctx context.Context, provider, model string, period budget.Period) (int64, int64, error) {
	providerCount, err := countAdmissions(ctx, s.db, provider, "", period)
	if err != nil {
		return 0, 0, fmt.Errorf("read budget counts: %w", err)
	}
	modelCount, err := countAdmissions(ctx, s.db, provider, model, period)
	if err != nil {
		return 0, 0, fmt.Errorf("read budget counts: %w", err)
	}
	return providerCount, modelCount, nil
}

// countAdmissions counts the admitted attempts of one scope in the period.
// The period bounds are inclusive of the start and exclusive of the end, the
// same rule the admission uses. An empty model counts the provider scope.
func countAdmissions(ctx context.Context, q queryer, provider, model string, period budget.Period) (int64, error) {
	stmt := `SELECT COUNT(*) FROM budget_admissions WHERE provider = ? AND admitted_at >= ? AND admitted_at < ?`
	args := []any{provider, ts(period.Start), ts(period.End)}
	if model != "" {
		stmt += ` AND model = ?`
		args = append(args, model)
	}
	var n int64
	if err := q.QueryRowContext(ctx, stmt, args...).Scan(&n); err != nil {
		return 0, classify(err)
	}
	return n, nil
}

// attemptCharged reports whether the attempt identity was already charged.
func attemptCharged(ctx context.Context, q queryer, attemptID string) (bool, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM budget_admissions WHERE attempt_id = ?`, attemptID).Scan(&n); err != nil {
		return false, classify(err)
	}
	return n > 0, nil
}

// isUniqueViolation reports whether the error is the unique constraint of the
// attempt identity, so a redelivered attempt is refused with the same error
// as one that was already charged.
//
// Only the uniqueness codes count. The other constraint violations — a NOT
// NULL column that got an empty value, for instance — are real faults and
// keep their own classification instead of hiding behind
// ErrAttemptAdmitted.
func isUniqueViolation(err error) bool {
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	// The driver enables extended result codes, so the code says which
	// constraint was violated: a TEXT PRIMARY KEY reports the primary key
	// code, a UNIQUE column the unique one.
	switch se.Code() {
	case sqlitelib.SQLITE_CONSTRAINT_PRIMARYKEY, sqlitelib.SQLITE_CONSTRAINT_UNIQUE:
		return true
	}
	return false
}

// queryer is the read surface the counting queries need, so they run inside
// a transaction or on the pool.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// BudgetCounts reports admitted counts for every scope in the period in one
// query, so the selector never issues one query per candidate.
type BudgetCounts struct {
	Providers map[string]int64
	Models    map[string]int64
}

// BudgetCounts reads all admitted counts of the period in a single query.
func (s *Store) BudgetCounts(ctx context.Context, period budget.Period) (BudgetCounts, error) {
	out := BudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}
	rows, err := s.db.QueryContext(ctx, `SELECT provider, model, COUNT(*) FROM budget_admissions WHERE admitted_at >= ? AND admitted_at < ? GROUP BY provider, model`, ts(period.Start), ts(period.End))
	if err != nil {
		return BudgetCounts{}, fmt.Errorf("read budget counts: %w", classify(err))
	}
	defer rows.Close()
	for rows.Next() {
		var provider, model string
		var n int64
		if err := rows.Scan(&provider, &model, &n); err != nil {
			return BudgetCounts{}, fmt.Errorf("read budget counts: %w", classify(err))
		}
		out.Providers[provider] += n
		if model != "" {
			out.Models[settings.Identity{Provider: provider, Model: model}.Key()] += n
		}
	}
	if err := rows.Err(); err != nil {
		return BudgetCounts{}, fmt.Errorf("read budget counts: %w", classify(err))
	}
	return out, nil
}
