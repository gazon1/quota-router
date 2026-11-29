// Controller state and latest-state reads: the state the controller owns and
// the newest observation per provider.

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gazon1/quota-router/internal/store/sqlc"
)

// PollState reports when a provider was last polled and last succeeded. A zero
// success time means no attempt has established quota yet.
func (s *Store) PollState(ctx context.Context, provider string) (attemptAt, successAt time.Time, err error) {
	row, err := s.q.GetPollState(ctx, provider)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, classify(err)
	}
	if attemptAt, err = parseTS(row.LastAttemptAt); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if row.LastSuccessAt != nil {
		if successAt, err = parseTS(*row.LastSuccessAt); err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	return attemptAt, successAt, nil
}

// PollStates returns the latest poll anchor per provider in one query: when
// each provider was last durably polled. A provider without a row maps to the
// zero time, which readers treat as stale, so callers that hold several
// providers avoid one query per provider just to learn the same absence.
func (s *Store) PollStates(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.q.ListPollStates(ctx)
	if err != nil {
		return nil, classify(err)
	}
	out := map[string]time.Time{}
	for _, row := range rows {
		at, err := parseTS(row.LastAttemptAt)
		if err != nil {
			return nil, err
		}
		out[row.Provider] = at
	}
	return out, nil
}

// SaveControllerState stores one controller key. The latest write wins.
func (s *Store) SaveControllerState(ctx context.Context, key, value string, updatedAt time.Time) error {
	if key == "" {
		return errors.New("controller state: key must not be empty")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		// The generated query runs inside this transaction, but the
		// transaction itself stays handwritten: sqlc writes the statement,
		// this method owns the commit and the rollback.
		err := s.q.WithTx(tx).UpsertControllerState(ctx, sqlc.UpsertControllerStateParams{
			Key:       key,
			Value:     value,
			UpdatedAt: ts(updatedAt),
		})
		return classify(err)
	})
}

// ControllerState reads one controller key; ok is false when it was never written.
func (s *Store) ControllerState(ctx context.Context, key string) (value string, ok bool, err error) {
	value, err = s.q.GetControllerState(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, classify(err)
	}
	return value, true, nil
}

// LatestQuotaSnapshot returns the newest snapshot per provider with its windows.
// It is a diagnostic about observations, not the routing state: the row is
// chosen by newestPerProvider, the newest observation per provider. Retention
// spares these rows too, but the state routing uses is the committed cycle.
func (s *Store) LatestQuotaSnapshot(ctx context.Context) ([]QuotaSnapshot, error) {
	// One read transaction: a prune running between the snapshot query and the
	// window queries would otherwise delete the selected rows (and cascade their
	// windows), so the caller would get a snapshot with no windows.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, classify(err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT id, provider, state, unknown_reason, source, confidence, observed_at, error
		 FROM quota_snapshots WHERE `+newestPerProvider("quota_snapshots"))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []QuotaSnapshot
	ids := []int64{}
	for rows.Next() {
		var (
			id              int64
			snap            QuotaSnapshot
			reason, errText sql.NullString
			observedAt      string
		)
		if err := rows.Scan(&id, &snap.Provider, &snap.State, &reason, &snap.Source, &snap.Confidence, &observedAt, &errText); err != nil {
			return nil, classify(err)
		}
		if snap.ObservedAt, err = parseTS(observedAt); err != nil {
			return nil, err
		}
		if reason.Valid {
			r := UnknownReason(reason.String)
			snap.UnknownReason = &r
		}
		snap.Error = errText.String
		out = append(out, snap)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	// Windows are read on the same transaction, before it goes away.
	rows.Close()
	for i, id := range ids {
		windows, err := windows(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		out[i].Windows = windows
	}
	return out, nil
}

func windows(ctx context.Context, tx *sql.Tx, snapshotID int64) ([]QuotaWindow, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT window, unit, limit_value, used_value, remaining_value, reset_at
		 FROM quota_windows WHERE snapshot_id = ? ORDER BY window`, snapshotID)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []QuotaWindow
	for rows.Next() {
		var (
			w       QuotaWindow
			unit    sql.NullString
			resetAt sql.NullString
		)
		if err := rows.Scan(&w.Window, &unit, &w.Limit, &w.Used, &w.Remaining, &resetAt); err != nil {
			return nil, classify(err)
		}
		w.Unit = unit.String
		if resetAt.Valid {
			t, err := parseTS(resetAt.String)
			if err != nil {
				return nil, err
			}
			w.ResetAt = &t
		}
		out = append(out, w)
	}
	return out, classify(rows.Err())
}

// LatestProviderHealth returns the newest health observation per provider.
func (s *Store) LatestProviderHealth(ctx context.Context) ([]HealthRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, state, observed_at, error, cooldown_until
		 FROM provider_health WHERE `+newestPerProvider("provider_health"))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []HealthRecord
	for rows.Next() {
		var (
			h             HealthRecord
			observed      string
			errText       sql.NullString
			cooldownUntil sql.NullString
		)
		if err := rows.Scan(&h.Provider, &h.State, &observed, &errText, &cooldownUntil); err != nil {
			return nil, classify(err)
		}
		if h.ObservedAt, err = parseTS(observed); err != nil {
			return nil, err
		}
		h.Error = errText.String
		if cooldownUntil.Valid {
			t, err := parseTS(cooldownUntil.String)
			if err != nil {
				return nil, err
			}
			h.CooldownUntil = &t
		}
		out = append(out, h)
	}
	return out, classify(rows.Err())
}
