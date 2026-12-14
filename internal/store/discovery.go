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
}

// SaveDiscovery persists one refresh of one provider: the state of the
// refresh and the models it found, in one transaction.
//
// The entries of a refresh that established a listing replace the entries of
// the provider, because a model the provider no longer lists is gone from the
// provider. The first time a model was seen is kept, so the history of the
// catalogue survives a refresh. The state row keeps the last success, so a
// failed refresh reports the failure without touching the last good result.
func (s *Store) SaveDiscovery(ctx context.Context, refresh DiscoveryRefresh) error {
	state := refresh.State
	return s.tx(ctx, func(tx *sql.Tx) error {
		if refresh.Established {
			for _, e := range refresh.Entries {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO model_discovery_entry (provider, model_id, first_seen_at, last_seen_at)
					 VALUES (?, ?, ?, ?)
					 ON CONFLICT (provider, model_id) DO UPDATE SET last_seen_at = excluded.last_seen_at`,
					e.Provider, e.ModelID, ts(e.FirstSeenAt), ts(e.LastSeenAt)); err != nil {
					return err
				}
			}
			// A model the provider no longer lists is gone from the provider,
			// but the operator's own metadata about it is not here: the
			// catalogue keeps it and reports the model as missing.
			if err := deleteStaleEntries(ctx, tx, state.Provider, refresh.Entries); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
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
			   last_attempt_at = excluded.last_attempt_at,
			   state = excluded.state,
			   error = excluded.error`,
			state.Provider, nullString(tsOrEmpty(state.LastSuccessAt)), ts(state.LastAttemptAt), state.State, state.Error)
		return err
	})
}

// deleteStaleEntries removes the entries of one provider that the last
// refresh did not find.
func deleteStaleEntries(ctx context.Context, tx *sql.Tx, provider string, entries []DiscoveryEntry) error {
	if len(entries) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM model_discovery_entry WHERE provider = ?`, provider)
		return err
	}
	args := make([]any, 0, len(entries)+1)
	args = append(args, provider)
	placeholders := ""
	for i, e := range entries {
		if i > 0 {
			placeholders += ","
		}
		placeholders += "?"
		args = append(args, e.ModelID)
	}
	_, err := tx.ExecContext(ctx,
		`DELETE FROM model_discovery_entry WHERE provider = ? AND model_id NOT IN (`+placeholders+`)`, args...)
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
		`SELECT provider, model_id, first_seen_at, last_seen_at FROM model_discovery_entry`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	out := map[string][]DiscoveryEntry{}
	for rows.Next() {
		var (
			entry               DiscoveryEntry
			firstSeen, lastSeen string
		)
		if err := rows.Scan(&entry.Provider, &entry.ModelID, &firstSeen, &lastSeen); err != nil {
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
