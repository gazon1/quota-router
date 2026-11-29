// Poll cycles: the snapshot, the health observation and the poll-state anchor
// of one polling attempt, persisted and read as a unit.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/store/sqlc"
)

// PollCycle is one provider's latest poll cycle: the snapshot the poller
// committed, the health observation that came with it and the attempt anchor
// that backs the snapshot's freshness. A cycle is persisted in one transaction
// and read back in one, so a snapshot can never be paired with an anchor or a
// health observation from a different cycle. The three rows of a cycle share
// one poll_cycle_id, which is how the read picks them: the latest committed
// cycle of a provider, not three independently "newest" rows.
type PollCycle struct {
	Provider  string
	CycleID   int64
	Snapshot  QuotaSnapshot
	Health    HealthRecord
	AttemptAt time.Time
}

// PollCycles returns the latest poll cycle per provider. The snapshot, the
// health observation and the freshness anchor of a cycle are read inside a
// single read transaction and joined on the cycle id they share, so a cycle is
// only ever read as the three rows it was written as. A snapshot whose health
// observation or poll state carries a different cycle id is not a cycle and
// yields no row at all: the provider is absent from the map and readers treat
// absence as stale, so a mismatched or half-written cycle can never produce
// actionable quota. A provider without a committed cycle is absent for the same
// reason.
func (s *Store) PollCycles(ctx context.Context) (map[string]PollCycle, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, classify(err)
	}
	defer tx.Rollback()

	cycles := map[string]PollCycle{}

	// One join, one cycle id: the snapshot, the health observation and the
	// anchor must carry the same poll_cycle_id, and it must be the provider's
	// highest committed cycle. The health observation is the newest row of that
	// cycle, so a cycle that appended a second observation still reads as one.
	rows, err := tx.QueryContext(ctx,
		`SELECT s.id, s.provider, s.poll_cycle_id, s.state, s.unknown_reason, s.source, s.confidence, s.observed_at, s.error,
		        h.state, h.observed_at, h.error, h.cooldown_until,
		        p.last_attempt_at
		 FROM quota_snapshots s
		 JOIN provider_health h
		   ON h.provider = s.provider
		  AND h.poll_cycle_id = s.poll_cycle_id
		  AND h.id = (SELECT MAX(h2.id) FROM provider_health h2
		                WHERE h2.provider = h.provider AND h2.poll_cycle_id = h.poll_cycle_id)
		 JOIN poll_state p
		   ON p.provider = s.provider
		  AND p.poll_cycle_id = s.poll_cycle_id
		 WHERE s.poll_cycle_id IS NOT NULL
		   AND s.poll_cycle_id = (SELECT MAX(c.poll_cycle_id) FROM quota_snapshots c WHERE c.provider = s.provider)`)
	if err != nil {
		return nil, classify(err)
	}
	ids := map[string]int64{}
	var order []string
	for rows.Next() {
		var (
			id              int64
			cycleID         int64
			snap            QuotaSnapshot
			reason, errText sql.NullString
			observedAt      string
			health          HealthRecord
			hErrText        sql.NullString
			cooldownUntil   sql.NullString
			hObservedAt     string
			attemptAt       string
		)
		if err := rows.Scan(&id, &snap.Provider, &cycleID, &snap.State, &reason, &snap.Source,
			&snap.Confidence, &observedAt, &errText,
			&health.State, &hObservedAt, &hErrText, &cooldownUntil,
			&attemptAt); err != nil {
			rows.Close()
			return nil, classify(err)
		}
		if snap.ObservedAt, err = parseTS(observedAt); err != nil {
			rows.Close()
			return nil, err
		}
		if reason.Valid {
			r := UnknownReason(reason.String)
			snap.UnknownReason = &r
		}
		snap.Error = errText.String
		health.Provider = snap.Provider
		if health.ObservedAt, err = parseTS(hObservedAt); err != nil {
			rows.Close()
			return nil, err
		}
		health.Error = hErrText.String
		if cooldownUntil.Valid {
			t, err := parseTS(cooldownUntil.String)
			if err != nil {
				rows.Close()
				return nil, err
			}
			health.CooldownUntil = &t
		}
		attempt, err := parseTS(attemptAt)
		if err != nil {
			rows.Close()
			return nil, err
		}
		cycle := cycles[snap.Provider]
		cycle.Provider = snap.Provider
		cycle.CycleID = cycleID
		cycle.Snapshot = snap
		cycle.Health = health
		cycle.AttemptAt = attempt
		cycles[snap.Provider] = cycle
		ids[snap.Provider] = id
		order = append(order, snap.Provider)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, classify(err)
	}
	rows.Close()
	windowsBySnapshot := map[int64][]QuotaWindow{}
	if len(order) > 0 {
		args := make([]any, 0, len(order))
		placeholders := make([]string, len(order))
		for i, p := range order {
			placeholders[i] = "?"
			args = append(args, ids[p])
		}
		rows2, err := tx.QueryContext(ctx,
			`SELECT snapshot_id, window, unit, limit_value, used_value, remaining_value, reset_at
			 FROM quota_windows WHERE snapshot_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY snapshot_id, window`,
			args...)
		if err != nil {
			return nil, classify(err)
		}
		for rows2.Next() {
			var (
				snapshotID int64
				w          QuotaWindow
				unit       sql.NullString
				resetAt    sql.NullString
			)
			if err := rows2.Scan(&snapshotID, &w.Window, &unit, &w.Limit, &w.Used, &w.Remaining, &resetAt); err != nil {
				rows2.Close()
				return nil, classify(err)
			}
			w.Unit = unit.String
			if resetAt.Valid {
				t, err := parseTS(resetAt.String)
				if err != nil {
					rows2.Close()
					return nil, err
				}
				w.ResetAt = &t
			}
			windowsBySnapshot[snapshotID] = append(windowsBySnapshot[snapshotID], w)
		}
		if err := rows2.Err(); err != nil {
			rows2.Close()
			return nil, classify(err)
		}
		rows2.Close()
	}
	for _, p := range order {
		c := cycles[p]
		c.Snapshot.Windows = windowsBySnapshot[ids[p]]
		cycles[p] = c
	}

	return cycles, nil
}

// PollResult is one polling cycle as it is persisted: the snapshot, the health
// observation and the local timestamps of the same attempt. They are one value
// because they are one cycle — a reader has to be able to tell which attempt
// every row of it came from.
//
// The two timestamps are local, and they say different things:
//
//   - AttemptedAt is when this system finished the attempt and recorded it.
//     It anchors the freshness of the cycle: how long ago the provider was
//     actually asked.
//   - SuccessAt is when this system received a usable result. It is nil when
//     the attempt established no quota, which is what keeps the provider's
//     last successful poll out of the failure history.
//
// The provider's own timestamp stays on the snapshot, where it belongs: it says
// when the provider claims it observed the quota, and it is checked for
// plausibility on read.
type PollResult struct {
	Provider    string
	Snapshot    QuotaSnapshot
	Health      HealthRecord
	AttemptedAt time.Time
	SuccessAt   *time.Time
}

// SavePollResult persists one poll cycle — the snapshot, the health observation
// and the poll-state anchor — inside a single transaction, so a cycle is never
// observable half-written: either all three land, or none do and the cycle fails
// without advancing the freshness anchor behind a snapshot that was not stored.
// The snapshot, its health observation and the poll-state anchor of the cycle
// share one poll_cycle_id, so a reader can always tell which cycle a row of each
// kind belongs to instead of re-deriving recency per table. last_success_at never
// moves backwards: a cycle that does not establish quota keeps the success time of
// the cycle before it.
//
// This is the only writer of quota_snapshots, provider_health and poll_state.
// The store exposes no writer for a single row of a cycle, because a row
// written on its own would carry no poll_cycle_id and would therefore be
// invisible to PollCycles: it could neither be read as quota nor advance the
// freshness anchor.
func (s *Store) SavePollResult(ctx context.Context, result PollResult) error {
	cycle, err := preparePollCycle(result)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		// The generated queries run inside this transaction, but the
		// transaction itself stays handwritten: sqlc writes the statements,
		// this method owns the commit and the rollback.
		return s.writePollCycle(ctx, s.q.WithTx(tx), cycle)
	})
}

// pollCycleWrite holds the values of one polling cycle. The cycle is
// prepared once and then written as a unit, so the statements of a cycle
// cannot drift apart from the values they were prepared with.
type pollCycleWrite struct {
	provider      string
	snapshot      QuotaSnapshot
	unknownReason *string
	health        HealthRecord
	cooldownUntil *string
	success       *string
	attemptAt     time.Time
}

// preparePollCycle validates a poll result and turns it into the values the
// statements of the cycle write.
func preparePollCycle(result PollResult) (pollCycleWrite, error) {
	provider := result.Provider
	snap := result.Snapshot
	health := result.Health
	attemptAt := result.AttemptedAt
	if provider == "" {
		return pollCycleWrite{}, errors.New("poll result: provider must not be empty")
	}
	if attemptAt.IsZero() {
		return pollCycleWrite{}, errors.New("poll result: attempt time must be set")
	}
	var successAt time.Time
	if result.SuccessAt != nil {
		successAt = *result.SuccessAt
	}
	// A success time after the attempt time cannot be a local success: it is a
	// provider clock running ahead of ours. Clamping it to the attempt time
	// keeps the cycle writable — a clock skew must not turn a valid observation
	// into a failed transaction — while the stored success stays inside the
	// attempt it belongs to. The reader treats a future-dated observation as
	// untrusted on its own.
	if successAt.After(attemptAt) {
		successAt = attemptAt
	}
	if err := snap.Validate(); err != nil {
		return pollCycleWrite{}, fmt.Errorf("quota snapshot: %w", err)
	}
	if err := health.Validate(); err != nil {
		return pollCycleWrite{}, fmt.Errorf("provider health: %w", err)
	}
	if snap.Provider != provider || health.Provider != provider {
		return pollCycleWrite{}, fmt.Errorf("poll result: provider mismatch: snapshot %q health %q cycle %q", snap.Provider, health.Provider, provider)
	}
	var reason *string
	if snap.UnknownReason != nil {
		r := string(*snap.UnknownReason)
		reason = &r
	}
	var success *string
	if !successAt.IsZero() {
		v := ts(successAt)
		success = &v
	}
	var cooldownUntil *string
	if health.CooldownUntil != nil && !health.CooldownUntil.IsZero() {
		v := ts(*health.CooldownUntil)
		cooldownUntil = &v
	}
	return pollCycleWrite{
		provider:      provider,
		snapshot:      snap,
		unknownReason: reason,
		health:        health,
		cooldownUntil: cooldownUntil,
		success:       success,
		attemptAt:     attemptAt,
	}, nil
}

// writePollCycle writes the statements of one polling cycle with the
// generated queries. The caller owns the transaction: the statements run
// inside it, and the cycle becomes visible only when the caller commits.
func (s *Store) writePollCycle(ctx context.Context, q *sqlc.Queries, cycle pollCycleWrite) error {
	// The next cycle id is the highest one any of the provider's three
	// tables still holds, so a cycle id is never reused while one of its
	// rows survives: retention may delete a snapshot and keep its health
	// observation, and a reused id would let the two be paired again.
	cycleID, err := q.NextPollCycleID(ctx, cycle.provider)
	if err != nil {
		return classify(err)
	}
	id, err := q.InsertQuotaSnapshot(ctx, sqlc.InsertQuotaSnapshotParams{
		Provider:      cycle.snapshot.Provider,
		PollCycleID:   &cycleID,
		State:         string(cycle.snapshot.State),
		UnknownReason: cycle.unknownReason,
		Source:        cycle.snapshot.Source,
		Confidence:    string(cycle.snapshot.Confidence),
		ObservedAt:    ts(cycle.snapshot.ObservedAt),
		Error:         nullString(cycle.snapshot.Error),
	})
	if err != nil {
		return classify(err)
	}
	for _, w := range cycle.snapshot.Windows {
		var resetAt *string
		if w.ResetAt != nil {
			r := ts(*w.ResetAt)
			resetAt = &r
		}
		if err := q.InsertQuotaWindow(ctx, sqlc.InsertQuotaWindowParams{
			SnapshotID:     id,
			Window:         w.Window,
			Unit:           nullString(w.Unit),
			LimitValue:     w.Limit,
			UsedValue:      w.Used,
			RemainingValue: w.Remaining,
			ResetAt:        resetAt,
		}); err != nil {
			return classify(err)
		}
	}
	if err := cycle.health.Validate(); err != nil {
		return fmt.Errorf("provider health: %w", err)
	}
	if err := q.InsertProviderHealth(ctx, sqlc.InsertProviderHealthParams{
		Provider:      cycle.health.Provider,
		PollCycleID:   &cycleID,
		State:         string(cycle.health.State),
		ObservedAt:    ts(cycle.health.ObservedAt),
		Error:         nullString(cycle.health.Error),
		CooldownUntil: cycle.cooldownUntil,
	}); err != nil {
		return classify(err)
	}
	return classify(q.UpsertPollState(ctx, sqlc.UpsertPollStateParams{
		Provider:      cycle.provider,
		PollCycleID:   &cycleID,
		LastAttemptAt: ts(cycle.attemptAt),
		LastSuccessAt: cycle.success,
	}))
}
