// Shared helpers: the timestamp format every column uses, the NULL conversion
// and the transaction wrapper the write paths share.

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// tsLayout is the fixed-width UTC layout every timestamp column uses, so
// retention can compare text and a backup stays readable.
//
// Nanoseconds, not milliseconds: observations that differ only below a
// millisecond would otherwise collapse into a tie, and the tie is broken by id —
// so a stale observation that arrived late could outrank a newer one and become
// the current state. RFC 3339 with 9 fractional digits keeps the fixed width and
// lexicographic order.
const tsLayout = "2006-01-02T15:04:05.000000000Z"

func ts(t time.Time) string { return t.UTC().Format(tsLayout) }

// tx runs fn in one transaction and rolls back on any error.
func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return classify(err)
	}
	return nil
}

func parseTS(v string) (time.Time, error) {
	t, err := time.Parse(tsLayout, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("stored timestamp %q: %w", v, err)
	}
	return t, nil
}

func nullString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// boundedLimit resolves a requested limit: zero means the default, and the
// result never exceeds the cap. A query never reads the whole table.
func boundedLimit(limit, defaultLimit, maxLimit int) int {
	if limit <= 0 {
		limit = defaultLimit
	}
	return min(limit, maxLimit)
}

// appendTimeBounds adds the inclusive window bounds to a WHERE clause. A zero
// bound is open.
func appendTimeBounds(where []string, args []any, column string, since, until time.Time) ([]string, []any) {
	if !since.IsZero() {
		where = append(where, column+" >= ?")
		args = append(args, ts(since))
	}
	if !until.IsZero() {
		where = append(where, column+" <= ?")
		args = append(args, ts(until))
	}
	return where, args
}
