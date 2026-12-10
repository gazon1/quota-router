// Routing history: decisions and their candidates, shadow evaluations and the
// session affinity pins.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RouteOutcome is everything one routing request commits: the decision audit
// record, the session pin, the optional performance hysteresis and the alias
// handoff document.
type RouteOutcome struct {
	Decision    RoutingDecisionRecord
	Affinity    *SessionAffinity
	Performance *PerformanceSessionState
	// AliasState is the canonical JSON of the alias DecisionDoc, or empty when
	// no publisher is attached.
	AliasState     string
	AliasUpdatedAt time.Time
}

// CommitRouteOutcome writes the whole routing outcome in one transaction: the
// decision, the pin, the hysteresis and the alias state are committed together
// or not at all. A caller that reports success can then rely on every part
// being durable, and a failure leaves no half-applied routing state.
func (s *Store) CommitRouteOutcome(ctx context.Context, o RouteOutcome) error {
	if err := o.Decision.Validate(); err != nil {
		return fmt.Errorf("routing decision: %w", err)
	}
	if o.Affinity != nil {
		if err := o.Affinity.Validate(); err != nil {
			return fmt.Errorf("session affinity: %w", err)
		}
	}
	if o.Performance != nil {
		if err := o.Performance.Validate(); err != nil {
			return fmt.Errorf("performance session state: %w", err)
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := insertRoutingDecision(ctx, tx, o.Decision); err != nil {
			return err
		}
		if o.Affinity != nil {
			if err := upsertSessionAffinity(ctx, tx, *o.Affinity); err != nil {
				return err
			}
		}
		if o.Performance != nil {
			if err := upsertPerformanceSession(ctx, tx, *o.Performance); err != nil {
				return err
			}
		}
		if o.AliasState != "" {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO controller_state (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				"alias_state", o.AliasState, ts(o.AliasUpdatedAt))
			if err != nil {
				return classify(err)
			}
		}
		return nil
	})
}

// SaveRoutingDecision appends a routing decision audit record together with the
// candidates the selector evaluated.
//
// Both are written in one transaction: a decision whose candidates are missing
// is not valid history, and a candidate row without its decision is an orphan.
// A failure anywhere in the write leaves the database exactly as it was.
func (s *Store) SaveRoutingDecision(ctx context.Context, r RoutingDecisionRecord) error {
	if err := r.Validate(); err != nil {
		return fmt.Errorf("routing decision: %w", err)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		return insertRoutingDecision(ctx, tx, r)
	})
}

// insertRoutingDecision writes one decision and its candidates inside tx.
func insertRoutingDecision(ctx context.Context, tx *sql.Tx, r RoutingDecisionRecord) error {
	var affinityExpiresAt *string
	if r.AffinityExpiresAt != nil && !r.AffinityExpiresAt.IsZero() {
		v := ts(*r.AffinityExpiresAt)
		affinityExpiresAt = &v
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO routing_decisions
		   (decision_id, policy_version, session_id, selected_alias, selected_provider, task_class, explicit,
		    requested_alias, requested_provider, selected_reason_code, selected_reason, affinity_expires_at,
		    payload, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.DecisionID, r.PolicyVersion, r.SessionID, nullString(r.SelectedAlias), nullString(r.SelectedProvider),
		nullString(r.TaskClass), r.Explicit,
		nullString(r.RequestedAlias), nullString(r.RequestedProvider),
		nullString(r.SelectedReasonCode), nullString(r.SelectedReason), affinityExpiresAt,
		r.Payload, ts(r.CreatedAt))
	if err != nil {
		return classify(err)
	}
	rowID, err := res.LastInsertId()
	if err != nil {
		return classify(err)
	}
	for _, c := range r.Candidates {
		if err := insertDecisionCandidate(ctx, tx, rowID, r.DecisionID, r.CreatedAt, c); err != nil {
			return err
		}
	}
	return nil
}

// insertDecisionCandidate writes one evaluated candidate of a decision. The
// values that were not observed are written as NULL, never as a zero or a
// healthy-looking default.
func insertDecisionCandidate(ctx context.Context, tx *sql.Tx, rowID int64, decisionID string, createdAt time.Time, c RoutingDecisionCandidate) error {
	var quotaObservedAt, quotaResetAt, healthObservedAt, cooldownUntil *string
	for _, f := range []struct {
		dst **string
		src *time.Time
	}{
		{&quotaObservedAt, c.QuotaObservedAt},
		{&quotaResetAt, c.QuotaResetAt},
		{&healthObservedAt, c.HealthObservedAt},
		{&cooldownUntil, c.CooldownUntil},
	} {
		if f.src == nil || f.src.IsZero() {
			continue
		}
		v := ts(*f.src)
		*f.dst = &v
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO routing_decision_candidates
		   (decision_row_id, decision_id, ordinal, alias, provider, selected, eligible, eliminated_stage,
		    reason_code, reason, transient, quota_state, quota_unknown_reason, quota_observed_at, quota_reset_at,
		    health_state, health_reason, health_observed_at, cooldown_until, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rowID, decisionID, c.Ordinal, c.Alias, c.Provider, boolInt(c.Selected), boolInt(c.Eligible),
		nullString(c.EliminatedStage), c.ReasonCode, nullString(c.Reason), boolInt(c.Transient),
		nullString(c.QuotaState), nullString(c.QuotaUnknownReason), quotaObservedAt, quotaResetAt,
		nullString(c.HealthState), nullString(c.HealthReason), healthObservedAt, cooldownUntil, ts(createdAt))
	return classify(err)
}

// boolInt maps a flag to the integer SQLite stores in a CHECK-bounded column.
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// SaveShadowDecision appends one shadow evaluation.
//
// The write is best-effort by contract: a shadow record that cannot be stored
// must never change the live route, so the caller treats a failure here as a
// diagnostic, not as a routing error. A repeated evaluation of the same
// decision is ignored rather than counted twice.
func (s *Store) SaveShadowDecision(ctx context.Context, r ShadowDecisionRecord) error {
	if err := r.Validate(); err != nil {
		return fmt.Errorf("shadow decision: %w", err)
	}
	var snapshotAt *string
	if r.SnapshotAt != nil && !r.SnapshotAt.IsZero() {
		v := ts(*r.SnapshotAt)
		snapshotAt = &v
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO shadow_decisions
			   (shadow_id, decision_id, session_id, policy_version, config_fingerprint, task_class,
			    requested_alias, requested_provider, override_requested, suggested_alias, suggested_provider,
			    live_alias, live_provider, reason_code, reason, status, status_reason,
			    snapshot_at, payload, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (shadow_id) DO NOTHING`,
			r.ShadowID, nullString(r.DecisionID), r.SessionID, r.PolicyVersion, r.ConfigFingerprint,
			nullString(r.TaskClass), nullString(r.RequestedAlias), nullString(r.RequestedProvider),
			r.OverrideRequested,
			nullString(r.SuggestedAlias), nullString(r.SuggestedProvider),
			nullString(r.LiveAlias), nullString(r.LiveProvider),
			nullString(r.ReasonCode), nullString(r.Reason), r.Status, nullString(r.StatusReason),
			snapshotAt, r.Payload, ts(r.CreatedAt))
		return classify(err)
	})
}

// SaveSessionAffinity pins a session to a route. The latest write wins, except
// for created_at: a re-pin moves the alias and its expiry but not when the
// session was first pinned. Re-pinning the same alias with a fresh expiry is how
// an active session keeps its route alive.
func (s *Store) SaveSessionAffinity(ctx context.Context, a SessionAffinity) error {
	if err := a.Validate(); err != nil {
		return fmt.Errorf("session affinity: %w", err)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		return upsertSessionAffinity(ctx, tx, a)
	})
}

// upsertSessionAffinity writes one pin inside tx.
func upsertSessionAffinity(ctx context.Context, tx *sql.Tx, a SessionAffinity) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO session_affinity (session_id, alias, created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (session_id) DO UPDATE SET
		   alias = excluded.alias,
		   updated_at = excluded.updated_at,
		   expires_at = excluded.expires_at`,
		a.SessionID, a.Alias, ts(a.CreatedAt), ts(a.UpdatedAt), ts(a.ExpiresAt))
	return classify(err)
}

// SessionAffinity reads one session's pin; ok is false when none is stored. An
// expired pin is returned as found: the caller owns the clock it evaluates the
// pin against, and this preserves ok=false for "never pinned" only.
func (s *Store) SessionAffinity(ctx context.Context, sessionID string) (SessionAffinity, bool, error) {
	var (
		a                     SessionAffinity
		created, updated, exp string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, alias, created_at, updated_at, expires_at FROM session_affinity WHERE session_id = ?`, sessionID).
		Scan(&a.SessionID, &a.Alias, &created, &updated, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionAffinity{}, false, nil
	}
	if err != nil {
		return SessionAffinity{}, false, classify(err)
	}
	for _, f := range []struct {
		dst *time.Time
		src string
	}{{&a.CreatedAt, created}, {&a.UpdatedAt, updated}, {&a.ExpiresAt, exp}} {
		t, err := parseTS(f.src)
		if err != nil {
			return SessionAffinity{}, false, err
		}
		*f.dst = t
	}
	return a, true, nil
}

// DeleteSessionAffinity removes a session's pin. A session that was never pinned
// is not an error: releasing twice is the documented, repeatable behaviour.
func (s *Store) DeleteSessionAffinity(ctx context.Context, sessionID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM session_affinity WHERE session_id = ?`, sessionID)
		return classify(err)
	})
}
