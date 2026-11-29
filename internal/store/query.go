// Reads over the canonical request/outcome events.
//
// Consumers (historical analysis, route comparison, metrics derivation) read
// events through this typed query instead of SQL, so the stored shape can
// change without every consumer changing with it.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// UsageQuery selects request/outcome events. Every field is optional: an empty
// filter matches every event in the window.
type UsageQuery struct {
	// Since and Until bound the observation time. A zero bound is open.
	Since, Until time.Time
	// Provider, Model and TaskClass narrow the events further. Empty matches
	// any value.
	Provider, Model, TaskClass string
	// DecisionIDs narrows the events to the attempts that were routed by one of
	// these decisions. Empty matches any decision.
	DecisionIDs []string
	// Limit bounds how many events are returned. Zero uses the default, and
	// the default is capped: a query never reads the whole table.
	Limit int
}

const (
	// defaultUsageQueryLimit is what a query without a limit returns.
	defaultUsageQueryLimit = 100
	// MaxUsageQueryLimit is the hard cap on one query. It is exported so a
	// consumer that reads in batches knows where the cap of one query is.
	MaxUsageQueryLimit = 1000
	// MaxShadowDecisionQueryLimit is the hard cap on one shadow decision
	// read. It is one above the report's evaluation limit on purpose: a
	// report that reads one row more than it analyses can tell that the
	// window holds more evaluations than it read.
	MaxShadowDecisionQueryLimit = MaxUsageQueryLimit + 1
)

// usageColumns is the column list of one stored event, in the order
// scanUsageRecord reads it.
const usageColumns = `request_id, attempt, event_id, schema_version, provider, model, task_class, route_source,
	input_tokens, input_provenance, output_tokens, output_provenance, source, outcome, error_class,
	stream_state, ttft_ms, latency_ms, decision_id, observed_at, observed_at_reported, received_at`

// scanUsageRecord reads one event row. A nullable column stays absent: it is
// never turned into a zero or an empty string.
func scanUsageRecord(row interface{ Scan(...any) error }) (UsageRecord, error) {
	var (
		u                                                    UsageRecord
		requestID, eventID                                   sql.NullString
		model, taskClass, routeSource, inputProv, outputProv sql.NullString
		errorClass, streamState                              sql.NullString
		input, output                                        sql.NullInt64
		ttft, latency                                        sql.NullInt64
		decisionID                                           sql.NullString
		observedAt, receivedAt                               string
		observedAtReported                                   int
	)
	err := row.Scan(&requestID, &u.Attempt, &eventID, &u.SchemaVersion, &u.Provider, &model,
		&taskClass, &routeSource, &input, &inputProv, &output, &outputProv, &u.Source, &u.Outcome,
		&errorClass, &streamState, &ttft, &latency, &decisionID, &observedAt, &observedAtReported, &receivedAt)
	if err != nil {
		return UsageRecord{}, err
	}
	// The request id and the event id are nullable: a source may report an
	// attempt without one. They stay empty, and an empty request id means the
	// attempt cannot be grouped with its siblings.
	u.RequestID = requestID.String
	u.EventID = eventID.String
	u.Model = model.String
	u.TaskClass = taskClass.String
	u.RouteSource = RouteSource(routeSource.String)
	u.InputTokens = intFromNull(&input)
	u.OutputTokens = intFromNull(&output)
	u.InputProvenance = TokenProvenance(inputProv.String)
	u.OutputProvenance = TokenProvenance(outputProv.String)
	u.ErrorClass = ErrorClass(errorClass.String)
	u.StreamState = StreamState(streamState.String)
	u.TTFTMS = int64FromNull(&ttft)
	u.LatencyMS = int64FromNull(&latency)
	u.DecisionID = decisionID.String
	u.ObservedAtReported = observedAtReported == 1
	if u.ObservedAt, err = parseTS(observedAt); err != nil {
		return UsageRecord{}, err
	}
	if u.ReceivedAt, err = parseTS(receivedAt); err != nil {
		return UsageRecord{}, err
	}
	return u, nil
}

func intFromNull(v *sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func int64FromNull(v *sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

// QueryUsageRecords returns the matching events, newest observation first.
//
// The order is by observation time and not by insertion: a report that arrived
// late describes an earlier moment, and a consumer sorting by insertion order
// would read it as the newest event.
func (s *Store) QueryUsageRecords(ctx context.Context, q UsageQuery) ([]UsageRecord, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultUsageQueryLimit
	}
	if limit > MaxUsageQueryLimit {
		limit = MaxUsageQueryLimit
	}
	var (
		where []string
		args  []any
	)
	if !q.Since.IsZero() {
		where = append(where, "observed_at >= ?")
		args = append(args, ts(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, "observed_at <= ?")
		args = append(args, ts(q.Until))
	}
	if q.Provider != "" {
		where = append(where, "provider = ?")
		args = append(args, q.Provider)
	}
	if q.Model != "" {
		where = append(where, "model = ?")
		args = append(args, q.Model)
	}
	if q.TaskClass != "" {
		where = append(where, "task_class = ?")
		args = append(args, q.TaskClass)
	}
	if len(q.DecisionIDs) > 0 {
		where = append(where, "decision_id IN ("+placeholders(len(q.DecisionIDs))+")")
		for _, id := range q.DecisionIDs {
			args = append(args, id)
		}
	}
	query := `SELECT ` + usageColumns + ` FROM usage_records`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY observed_at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []UsageRecord
	for rows.Next() {
		rec, err := scanUsageRecord(rows)
		if err != nil {
			return nil, classify(err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// UsageAnalysisQuery selects the events a historical analysis reads.
//
// The window is the primary bound: an analysis reads the events of one window,
// never the whole table. The limit is the second bound.
type UsageAnalysisQuery struct {
	// Since and Until bound the observation time. A zero bound is open.
	Since, Until time.Time
	// Provider, Model and TaskClass narrow the events further. Empty matches
	// any value.
	Provider, Model, TaskClass string
	// Limit bounds how many events are returned. Zero uses the default.
	Limit int
}

const (
	// defaultUsageAnalysisLimit is what an analysis query without a limit
	// returns.
	defaultUsageAnalysisLimit = 10000
	// MaxUsageAnalysisLimit is the hard cap on one analysis query. It is
	// larger than the operational query limit because an analysis aggregates
	// a window rather than showing recent rows, and it is still a cap: an
	// analysis never loads the whole history into memory.
	MaxUsageAnalysisLimit = 100000
)

// QueryUsageForAnalysis returns the events of one window for aggregation.
//
// The events come back newest observation first, and the limit keeps the
// newest ones: a truncated analysis describes the recent end of the window,
// not a random sample of it. A caller that needs to know it got a truncated
// view compares the number of rows it received with the limit it asked for.
func (s *Store) QueryUsageForAnalysis(ctx context.Context, q UsageAnalysisQuery) ([]UsageRecord, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultUsageAnalysisLimit
	}
	if limit > MaxUsageAnalysisLimit {
		limit = MaxUsageAnalysisLimit
	}
	var (
		where []string
		args  []any
	)
	if !q.Since.IsZero() {
		where = append(where, "observed_at >= ?")
		args = append(args, ts(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, "observed_at <= ?")
		args = append(args, ts(q.Until))
	}
	if q.Provider != "" {
		where = append(where, "provider = ?")
		args = append(args, q.Provider)
	}
	if q.Model != "" {
		where = append(where, "model = ?")
		args = append(args, q.Model)
	}
	if q.TaskClass != "" {
		where = append(where, "task_class = ?")
		args = append(args, q.TaskClass)
	}
	query := `SELECT ` + usageColumns + ` FROM usage_records`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY observed_at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []UsageRecord
	for rows.Next() {
		rec, err := scanUsageRecord(rows)
		if err != nil {
			return nil, classify(err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// UsageConflictQuery selects the recorded conflicts between two reports of the
// same event. Every field is optional: an empty filter matches every conflict.
type UsageConflictQuery struct {
	// RequestID narrows the conflicts to one request. Empty matches any.
	RequestID string
	// Attempt narrows the conflicts to one attempt. Zero matches any attempt.
	Attempt int
	// Since and Until bound the observation time. A zero bound is open.
	Since, Until time.Time
	// Limit bounds how many conflicts are returned. Zero uses the default, and
	// the default is capped: a query never reads the whole table.
	Limit int
}

// QueryUsageConflicts returns the conflicts between two reports of the same
// event, newest first.
//
// A conflict is what a consumer sees when two sources disagree about one
// attempt: the stored event keeps the first observation, and these rows keep
// both sides of the disagreement.
func (s *Store) QueryUsageConflicts(ctx context.Context, q UsageConflictQuery) ([]UsageConflict, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultUsageQueryLimit
	}
	if limit > MaxUsageQueryLimit {
		limit = MaxUsageQueryLimit
	}
	var (
		where []string
		args  []any
	)
	if q.RequestID != "" {
		where = append(where, "request_id = ?")
		args = append(args, q.RequestID)
	}
	if q.Attempt > 0 {
		where = append(where, "attempt = ?")
		args = append(args, q.Attempt)
	}
	if !q.Since.IsZero() {
		where = append(where, "observed_at >= ?")
		args = append(args, ts(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, "observed_at <= ?")
		args = append(args, ts(q.Until))
	}
	query := `SELECT request_id, attempt, report_id, field, original_value, original_provenance,
	                 incoming_value, incoming_provenance, source, observed_at, received_at
	          FROM usage_conflicts`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []UsageConflict
	for rows.Next() {
		var (
			c                          UsageConflict
			originalProv, incomingProv sql.NullString
			observedAt, receivedAt     string
		)
		if err := rows.Scan(&c.RequestID, &c.Attempt, &c.ReportID, &c.Field, &c.OriginalValue, &originalProv,
			&c.IncomingValue, &incomingProv, &c.Source, &observedAt, &receivedAt); err != nil {
			return nil, classify(err)
		}
		c.OriginalProvenance = TokenProvenance(originalProv.String)
		c.IncomingProvenance = TokenProvenance(incomingProv.String)
		if c.ObservedAt, err = parseTS(observedAt); err != nil {
			return nil, err
		}
		if c.ReceivedAt, err = parseTS(receivedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// LatestRoutingDecisions returns the newest routing decisions, newest first,
// each with the candidate set that was evaluated for it.
func (s *Store) LatestRoutingDecisions(ctx context.Context, limit int) ([]RoutingDecisionRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	// One read transaction: a decision and its candidate set are one historical
	// record. A prune running between the two reads would delete the decision
	// and cascade its candidates, and the caller would get a decision with an
	// incomplete candidate set — a record that never existed.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, classify(err)
	}
	defer tx.Rollback()

	out, err := latestRoutingDecisions(ctx, tx, limit)
	if err != nil {
		return nil, err
	}
	// The candidates are read for the decisions this call returned, in one
	// query: a candidate row belongs to the decision it was evaluated for, and
	// a decision without its candidates is not valid history.
	candidates, err := decisionCandidates(ctx, tx, out)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Candidates = candidates[out[i].DecisionID]
	}
	return out, nil
}

// ShadowDecisions returns the shadow evaluations in the window, newest first.
//
// The window bounds are inclusive and a zero bound is open. The limit is
// capped: a report reads a bounded window, never the whole table.
func (s *Store) ShadowDecisions(ctx context.Context, since, until time.Time, limit int) ([]ShadowDecisionRecord, error) {
	if limit <= 0 {
		limit = defaultUsageQueryLimit
	}
	if limit > MaxShadowDecisionQueryLimit {
		limit = MaxShadowDecisionQueryLimit
	}
	var (
		where []string
		args  []any
	)
	if !since.IsZero() {
		where = append(where, "created_at >= ?")
		args = append(args, ts(since))
	}
	if !until.IsZero() {
		where = append(where, "created_at <= ?")
		args = append(args, ts(until))
	}
	query := `SELECT shadow_id, decision_id, session_id, policy_version, config_fingerprint, task_class,
	                 requested_alias, requested_provider, suggested_alias, suggested_provider,
	                 live_alias, live_provider, reason_code, reason, status, status_reason,
	                 snapshot_at, payload, created_at
	          FROM shadow_decisions`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []ShadowDecisionRecord
	for rows.Next() {
		rec, err := scanShadowDecision(rows)
		if err != nil {
			return nil, classify(err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// scanShadowDecision reads one shadow evaluation. A nullable column stays
// absent: it is never turned into a zero or an empty string.
func scanShadowDecision(row interface{ Scan(...any) error }) (ShadowDecisionRecord, error) {
	var (
		rec                               ShadowDecisionRecord
		decisionID, taskClass             sql.NullString
		requestedAlias, requestedProvider sql.NullString
		suggestedAlias, suggestedProvider sql.NullString
		liveAlias, liveProvider           sql.NullString
		reasonCode, reason, statusReason  sql.NullString
		snapshotAt, createdAt             string
	)
	if err := row.Scan(&rec.ShadowID, &decisionID, &rec.SessionID, &rec.PolicyVersion, &rec.ConfigFingerprint,
		&taskClass, &requestedAlias, &requestedProvider, &suggestedAlias, &suggestedProvider,
		&liveAlias, &liveProvider, &reasonCode, &reason, &rec.Status, &statusReason,
		&snapshotAt, &rec.Payload, &createdAt); err != nil {
		return ShadowDecisionRecord{}, err
	}
	rec.DecisionID = decisionID.String
	rec.TaskClass = taskClass.String
	rec.RequestedAlias = requestedAlias.String
	rec.RequestedProvider = requestedProvider.String
	rec.SuggestedAlias = suggestedAlias.String
	rec.SuggestedProvider = suggestedProvider.String
	rec.LiveAlias = liveAlias.String
	rec.LiveProvider = liveProvider.String
	rec.ReasonCode = reasonCode.String
	rec.Reason = reason.String
	rec.StatusReason = statusReason.String
	if snapshotAt != "" {
		t, err := parseTS(snapshotAt)
		if err != nil {
			return ShadowDecisionRecord{}, err
		}
		rec.SnapshotAt = &t
	}
	t, err := parseTS(createdAt)
	if err != nil {
		return ShadowDecisionRecord{}, err
	}
	rec.CreatedAt = t
	return rec, nil
}

// placeholders builds the "?,?,?" list of a SQL IN clause.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// latestRoutingDecisions reads the newest decisions, newest first.
func latestRoutingDecisions(ctx context.Context, tx *sql.Tx, limit int) ([]RoutingDecisionRecord, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT decision_id, policy_version, session_id, selected_alias, selected_provider, task_class, explicit,
		        requested_alias, requested_provider, selected_reason_code, selected_reason, affinity_expires_at,
		        payload, created_at
		 FROM routing_decisions ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var out []RoutingDecisionRecord
	for rows.Next() {
		var (
			rec                        RoutingDecisionRecord
			alias, provider, taskClass sql.NullString
			requestedAlias             sql.NullString
			requestedProvider          sql.NullString
			selectedCode               sql.NullString
			selectedReason             sql.NullString
			affinityExpiresAt          sql.NullString
			explicit                   int
			createdAt                  string
		)
		if err := rows.Scan(&rec.DecisionID, &rec.PolicyVersion, &rec.SessionID, &alias, &provider,
			&taskClass, &explicit, &requestedAlias, &requestedProvider, &selectedCode, &selectedReason,
			&affinityExpiresAt, &rec.Payload, &createdAt); err != nil {
			return nil, classify(err)
		}
		rec.SelectedAlias = alias.String
		rec.SelectedProvider = provider.String
		rec.TaskClass = taskClass.String
		rec.Explicit = explicit == 1
		rec.RequestedAlias = requestedAlias.String
		rec.RequestedProvider = requestedProvider.String
		rec.SelectedReasonCode = selectedCode.String
		rec.SelectedReason = selectedReason.String
		if affinityExpiresAt.Valid {
			t, err := parseTS(affinityExpiresAt.String)
			if err != nil {
				return nil, fmt.Errorf("routing decision: %w", err)
			}
			rec.AffinityExpiresAt = &t
		}
		if rec.CreatedAt, err = parseTS(createdAt); err != nil {
			return nil, fmt.Errorf("routing decision: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	rows.Close()
	return out, nil
}

// decisionCandidates reads the candidate rows of the given decisions, grouped
// by the decision id they belong to.
func decisionCandidates(ctx context.Context, tx *sql.Tx, recs []RoutingDecisionRecord) (map[string][]RoutingDecisionCandidate, error) {
	out := map[string][]RoutingDecisionCandidate{}
	if len(recs) == 0 {
		return out, nil
	}
	placeholders := placeholders(len(recs))
	args := make([]any, 0, len(recs))
	for _, rec := range recs {
		args = append(args, rec.DecisionID)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT decision_id, ordinal, alias, provider, selected, eligible, eliminated_stage, reason_code,
		        reason, transient, quota_state, quota_unknown_reason, quota_observed_at, quota_reset_at,
		        health_state, health_reason, health_observed_at, cooldown_until
		 FROM routing_decision_candidates WHERE decision_id IN (`+placeholders+`) ORDER BY decision_id, ordinal`, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			decisionID                      string
			c                               RoutingDecisionCandidate
			selected, eligible, transient   int
			eliminatedStage                 sql.NullString
			reason                          sql.NullString
			quotaState, quotaReason         sql.NullString
			healthState, healthReason       sql.NullString
			quotaObservedAt, quotaResetAt   sql.NullString
			healthObservedAt, cooldownUntil sql.NullString
		)
		if err := rows.Scan(&decisionID, &c.Ordinal, &c.Alias, &c.Provider, &selected, &eligible, &eliminatedStage,
			&c.ReasonCode, &reason, &transient, &quotaState, &quotaReason, &quotaObservedAt, &quotaResetAt,
			&healthState, &healthReason, &healthObservedAt, &cooldownUntil); err != nil {
			return nil, classify(err)
		}
		c.Selected = selected == 1
		c.Eligible = eligible == 1
		c.Transient = transient == 1
		c.EliminatedStage = eliminatedStage.String
		c.Reason = reason.String
		c.QuotaState = quotaState.String
		c.QuotaUnknownReason = quotaReason.String
		c.HealthState = healthState.String
		c.HealthReason = healthReason.String
		for _, f := range []struct {
			dst **time.Time
			src sql.NullString
		}{
			{&c.QuotaObservedAt, quotaObservedAt},
			{&c.QuotaResetAt, quotaResetAt},
			{&c.HealthObservedAt, healthObservedAt},
			{&c.CooldownUntil, cooldownUntil},
		} {
			if !f.src.Valid {
				continue
			}
			t, err := parseTS(f.src.String)
			if err != nil {
				return nil, fmt.Errorf("routing decision candidate: %w", err)
			}
			*f.dst = &t
		}
		out[decisionID] = append(out[decisionID], c)
	}
	return out, classify(rows.Err())
}
