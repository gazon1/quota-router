// The persisted model discovery of the providers (issue #226).
//
// One refresh of one provider is written in one transaction: the state row
// and the entries of the listing either both land or neither does. A reader
// therefore never sees a state that says "ok" next to the models of an older
// refresh, and a failed write leaves the last known good result alone.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// DiscoveryState is the state of the refresh of one provider.
type DiscoveryState struct {
	Provider string
	// LastSuccessAt is when the last refresh established a listing. A later
	// failure leaves it alone, so the last good result stays visible.
	LastSuccessAt *time.Time
	// LastAttemptAt is when the last refresh ran, successful or not.
	LastAttemptAt time.Time
	// State is "unknown" before the first refresh, "ok" after a refresh that
	// established a listing and "degraded" after one that did not.
	State string
	// Error is the reason of the last failed refresh. It never carries a
	// credential: the adapter reports a closed reason code.
	Error string
}

// DiscoveryEntry is one model of one provider as the last good refresh found
// it.
type DiscoveryEntry struct {
	Provider    string
	ModelID     string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
	// AbsentSince is when the provider stopped listing the model. It is nil
	// while the provider still lists it. The record stays in the observed
	// catalogue until the grace of the absence passes, so one listing that
	// lost a model does not delete its history.
	AbsentSince *time.Time
}

// DiscoveryRefresh is one refresh of one provider: the state of the refresh
// and the models it found.
type DiscoveryRefresh struct {
	State DiscoveryState
	// Entries are the models the refresh found.
	Entries []DiscoveryEntry
	// Established reports whether the refresh produced a listing. A refresh
	// that did not leaves the models of the last good refresh alone: a
	// provider that stops answering must not erase what it answered before.
	Established bool
	// Grace is how long a model the provider no longer lists stays in the
	// observed catalogue. Zero removes it at the next refresh, which is the
	// behaviour of a deployment that sets no grace.
	Grace time.Duration
}

// ErrRefreshSuperseded means that a refresh was not written, because a
// newer refresh of the same provider is already on the disk.
//
// It is not a failure of the store: the store refused to write an older
// observation over a newer one, and it says so, so that the caller knows
// that its refresh was not applied and must not be published as if it were.
var ErrRefreshSuperseded = errors.New("a newer refresh of the provider is already stored")

// SaveDiscovery persists one refresh of one provider: the state of the
// refresh and the models it found, in one transaction.
//
// The entries of a refresh that established a listing replace the entries of
// the provider, because a model the provider no longer lists is gone from the
// provider. The first time a model was seen is kept, so the history of the
// catalogue survives a refresh. The state row keeps the last success, so a
// failed refresh reports the failure without touching the last good result.
//
// A refresh that is older than the one on the disk is not written at all: an
// observation that was overtaken by a later one does not describe the
// provider any more, and it may not put back a model that the later
// observation saw or a state that the later observation established.
func (s *Store) SaveDiscovery(ctx context.Context, refresh DiscoveryRefresh) error {
	state := refresh.State
	now := state.LastAttemptAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for _, e := range refresh.Entries {
		if e.Provider != "" && e.Provider != state.Provider {
			return fmt.Errorf("the model %q of the refresh of %q names the provider %q: a refresh describes one provider", e.ModelID, state.Provider, e.Provider)
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		// The refresh is compared with the one that is on the disk before
		// anything is written: an older refresh leaves the newer state
		// alone, and it leaves it whole - the models of the newer
		// refresh, the absence of a model and the state of the provider
		// are one thing and are not torn apart.
		var stored string
		err := tx.QueryRowContext(ctx,
			`SELECT last_attempt_at FROM model_discovery_state WHERE provider = ?`, state.Provider).Scan(&stored)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			if stored != "" && stored > ts(now) {
				// The refresh is older than the one on the disk: it
				// describes the provider no more, and it is not written.
				// The caller is told, so it does not publish a listing
				// that is not on the disk.
				return ErrRefreshSuperseded
			}
		}
		if refresh.Established {
			for _, e := range refresh.Entries {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO model_discovery_entry (provider, model_id, first_seen_at, last_seen_at, absent_since)
					 VALUES (?, ?, ?, ?, NULL)
					 ON CONFLICT (provider, model_id) DO UPDATE SET
					   last_seen_at = excluded.last_seen_at,
					   absent_since = NULL`,
					e.Provider, e.ModelID, ts(e.FirstSeenAt), ts(e.LastSeenAt)); err != nil {
					return err
				}
			}
			// A model the provider no longer lists is marked absent, and it
			// leaves the observed catalogue when the grace of the absence
			// passes. The operator's own metadata about it is not here: the
			// catalogue keeps it and reports the model as missing.
			if err := markAbsentEntries(ctx, tx, state.Provider, refresh.Entries, now, refresh.Grace); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO model_discovery_state (provider, last_success_at, last_attempt_at, state, error)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (provider) DO UPDATE SET
			   last_success_at = CASE
			       WHEN excluded.last_success_at IS NULL THEN model_discovery_state.last_success_at
			       WHEN model_discovery_state.last_success_at IS NULL
			            OR excluded.last_success_at > model_discovery_state.last_success_at
			           THEN excluded.last_success_at
			       ELSE model_discovery_state.last_success_at
			   END,
			   last_attempt_at = CASE
			       WHEN excluded.last_attempt_at >= model_discovery_state.last_attempt_at
			       THEN excluded.last_attempt_at
			       ELSE model_discovery_state.last_attempt_at
			   END,
			   state = CASE
			       WHEN excluded.last_attempt_at >= model_discovery_state.last_attempt_at
			       THEN excluded.state
			       ELSE model_discovery_state.state
			   END,
			   error = CASE
			       WHEN excluded.last_attempt_at >= model_discovery_state.last_attempt_at
			       THEN excluded.error
			       ELSE model_discovery_state.error
			   END`,
			state.Provider, nullString(tsOrEmpty(state.LastSuccessAt)), ts(state.LastAttemptAt), state.State, state.Error)
		return err
	})
}

// markAbsentEntries marks the entries of one provider that the last refresh
// did not find as absent, and removes the ones that have been absent for
// longer than the grace.
//
// The absence is dated by the refresh, so a listing that lost a model keeps
// the record and its history until the grace passes: the model disappears
// from the observed catalogue because the provider stopped listing it for
// long enough, not because one listing did not mention it.
func markAbsentEntries(ctx context.Context, tx *sql.Tx, provider string, entries []DiscoveryEntry, now time.Time, grace time.Duration) error {
	if len(entries) == 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE model_discovery_entry SET absent_since = COALESCE(absent_since, ?) WHERE provider = ?`,
			ts(now), provider); err != nil {
			return err
		}
	} else {
		args := make([]any, 0, len(entries)+1)
		args = append(args, ts(now))
		args = append(args, provider)
		placeholders := ""
		for i, e := range entries {
			if i > 0 {
				placeholders += ","
			}
			placeholders += "?"
			args = append(args, e.ModelID)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE model_discovery_entry SET absent_since = COALESCE(absent_since, ?)
			 WHERE provider = ? AND model_id NOT IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	// The models that have been absent for longer than the grace leave the
	// observed catalogue. Their history is in the operator's catalogue and
	// in the decisions of the controller, not in this table.
	cutoff := now.Add(-grace)
	_, err := tx.ExecContext(ctx,
		`DELETE FROM model_discovery_entry
		 WHERE provider = ? AND absent_since IS NOT NULL AND absent_since <= ?`,
		provider, ts(cutoff))
	return err
}

// DiscoveryStates returns the state of every provider that was refreshed.
func (s *Store) DiscoveryStates(ctx context.Context) (map[string]DiscoveryState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, last_success_at, last_attempt_at, state, error FROM model_discovery_state`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	out := map[string]DiscoveryState{}
	for rows.Next() {
		var (
			state     DiscoveryState
			successAt sql.NullString
			attemptAt string
		)
		if err := rows.Scan(&state.Provider, &successAt, &attemptAt, &state.State, &state.Error); err != nil {
			return nil, classify(err)
		}
		if successAt.Valid && successAt.String != "" {
			parsed, err := parseTS(successAt.String)
			if err != nil {
				return nil, classify(err)
			}
			state.LastSuccessAt = &parsed
		}
		parsed, err := parseTS(attemptAt)
		if err != nil {
			return nil, classify(err)
		}
		state.LastAttemptAt = parsed
		out[state.Provider] = state
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// DiscoveryEntries returns the models of every provider as the last good
// refresh found them.
func (s *Store) DiscoveryEntries(ctx context.Context) (map[string][]DiscoveryEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, model_id, first_seen_at, last_seen_at, absent_since FROM model_discovery_entry`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	out := map[string][]DiscoveryEntry{}
	for rows.Next() {
		var (
			entry               DiscoveryEntry
			firstSeen, lastSeen string
			absentSince         sql.NullString
		)
		if err := rows.Scan(&entry.Provider, &entry.ModelID, &firstSeen, &lastSeen, &absentSince); err != nil {
			return nil, classify(err)
		}
		first, err := parseTS(firstSeen)
		if err != nil {
			return nil, classify(err)
		}
		last, err := parseTS(lastSeen)
		if err != nil {
			return nil, classify(err)
		}
		entry.FirstSeenAt, entry.LastSeenAt = first, last
		if absentSince.Valid && absentSince.String != "" {
			parsed, err := parseTS(absentSince.String)
			if err != nil {
				return nil, classify(err)
			}
			entry.AbsentSince = &parsed
		}
		out[entry.Provider] = append(out[entry.Provider], entry)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// tsOrEmpty formats an optional timestamp for a nullable column.
func tsOrEmpty(t *time.Time) string {
	if t == nil {
		return ""
	}
	return ts(*t)
}
