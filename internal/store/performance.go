// The minimal state the performance hysteresis of issue #25 needs.
//
// It is one row per session and holds three facts: which route performance
// currently prefers, when the last performance-driven switch happened, and
// until when the session may not switch again. It holds no measurement: the
// summary is derived from the canonical events on every decision, so a row that
// outlives its evidence cannot make the selector read an old number.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PerformanceSessionState is the stored hysteresis state of one session.
type PerformanceSessionState struct {
	// SessionID is the session the state belongs to.
	SessionID string
	// Route is the alias performance currently prefers. Empty when the
	// preference has not displaced the configured order yet.
	Route string
	// SwitchedAt is when the last performance-driven switch happened. It is
	// nil when the session never switched because of performance.
	SwitchedAt *time.Time
	// CooldownUntil is until when the session may not switch again because of
	// that switch. It is nil when there is no cooldown.
	CooldownUntil *time.Time
	// UpdatedAt is when the row was last written.
	UpdatedAt time.Time
}

// Validate checks the fields the schema constrains.
func (p PerformanceSessionState) Validate() error {
	if p.SessionID == "" {
		return errors.New("session_id must not be empty")
	}
	if len(p.SessionID) > maxKey {
		return fmt.Errorf("session_id must be at most %d bytes", maxKey)
	}
	return nil
}

// SavePerformanceSessionState writes the hysteresis state of a session.
//
// The latest write wins: switched_at and cooldown_until are what the caller
// computed, and the store keeps them as they are. A row that no longer has a
// preferred route is still written, so the state says "no route" instead of
// saying nothing at all.
func (s *Store) SavePerformanceSessionState(ctx context.Context, p PerformanceSessionState) error {
	if err := p.Validate(); err != nil {
		return fmt.Errorf("performance session state: %w", err)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		return upsertPerformanceSession(ctx, tx, p)
	})
}

// upsertPerformanceSession writes one hysteresis row inside tx.
func upsertPerformanceSession(ctx context.Context, tx *sql.Tx, p PerformanceSessionState) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO performance_sessions (session_id, route, switched_at, cooldown_until, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (session_id) DO UPDATE SET
		   route = excluded.route,
		   switched_at = excluded.switched_at,
		   cooldown_until = excluded.cooldown_until,
		   updated_at = excluded.updated_at`,
		p.SessionID, p.Route, nullTime(p.SwitchedAt), nullTime(p.CooldownUntil), ts(p.UpdatedAt))
	return classify(err)
}

// PerformanceSession reads the hysteresis state of a session; ok is false when
// no state is stored.
func (s *Store) PerformanceSession(ctx context.Context, sessionID string) (PerformanceSessionState, bool, error) {
	var (
		p             PerformanceSessionState
		switchedAt    sql.NullString
		cooldownUntil sql.NullString
		updatedAt     string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, route, switched_at, cooldown_until, updated_at
		 FROM performance_sessions WHERE session_id = ?`, sessionID).
		Scan(&p.SessionID, &p.Route, &switchedAt, &cooldownUntil, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PerformanceSessionState{}, false, nil
	}
	if err != nil {
		return PerformanceSessionState{}, false, classify(err)
	}
	for _, f := range []struct {
		dst **time.Time
		src sql.NullString
	}{
		{&p.SwitchedAt, switchedAt},
		{&p.CooldownUntil, cooldownUntil},
	} {
		if !f.src.Valid {
			continue
		}
		t, err := parseTS(f.src.String)
		if err != nil {
			return PerformanceSessionState{}, false, err
		}
		*f.dst = &t
	}
	if p.UpdatedAt, err = parseTS(updatedAt); err != nil {
		return PerformanceSessionState{}, false, err
	}
	return p, true, nil
}

// nullTime formats an optional timestamp for a nullable column. A missing
// timestamp is NULL, never the zero time.
func nullTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return ts(*t)
}

// DeletePerformanceSession removes the hysteresis state of a session. A
// session without state is not an error.
func (s *Store) DeletePerformanceSession(ctx context.Context, sessionID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM performance_sessions WHERE session_id = ?`, sessionID)
		return classify(err)
	})
}
