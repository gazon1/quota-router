// Reads over the canonical request/outcome events.
//
// Consumers (historical analysis, route comparison, metrics derivation) read
// events through this typed query instead of SQL, so the stored shape can
// change without every consumer changing with it.

package store

import (
	"context"
	"database/sql"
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
	// Outcome and ErrorClass narrow the events to one normalized result.
	// Empty matches any value.
	Outcome    Outcome
	ErrorClass ErrorClass
	// DecisionIDs narrows the events to the attempts that were routed by one of
	// these decisions. Empty matches any decision.
	DecisionIDs []string
	// RequestIDs narrows the events to attempts of these requests.
	RequestIDs []string
	// Limit bounds how many events are returned. Zero uses the default, and
	// the default is capped: a query never reads the whole table.
	Limit int
	// CursorObservedAt and CursorID, when HasCursor is true, restrict the
	// result to rows strictly older than the cursor in the deterministic
	// (observed_at DESC, id DESC) order.
	CursorObservedAt time.Time
	CursorID         int64
	HasCursor        bool
}

// UsageTimestamp formats a usage timestamp in the fixed-width UTC form the
// usage columns use. Pagination cursors must use the same form or an
// RFC 3339 comparison can disagree with the stored text.
func UsageTimestamp(t time.Time) string { return ts(t) }

const (
	// defaultUsageQueryLimit is what a query without a limit returns.
	defaultUsageQueryLimit = 100
	// DefaultUsageQueryLimit is the exported name for consumers that need to
	// report the effective default page size.
	DefaultUsageQueryLimit = defaultUsageQueryLimit
	// MaxUsageQueryLimit is the hard cap on one query. It is exported so a
	// consumer that reads in batches knows where the cap of one query is.
	MaxUsageQueryLimit = 1000
)

// usageColumns is the column list of one stored event, in the order
// scanUsageRecord reads it.
const usageColumns = `id, request_id, attempt, event_id, schema_version, provider, model, task_class, route_source,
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
	err := row.Scan(&u.ID, &requestID, &u.Attempt, &eventID, &u.SchemaVersion, &u.Provider, &model,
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
	limit := boundedLimit(q.Limit, defaultUsageQueryLimit, MaxUsageQueryLimit)
	return s.queryUsageRecords(ctx, q, limit)
}

// UsagePage is one bounded page of usage history. HasMore says the caller may
// request another page; it is determined by reading one row past the page
// size, so it does not leak the overfetch into the public query shape.
type UsagePage struct {
	Records []UsageRecord
	HasMore bool
}

// QueryUsagePage returns at most q.Limit records and says whether another page
// exists. The lookahead row is never returned to the caller.
func (s *Store) QueryUsagePage(ctx context.Context, q UsageQuery) (UsagePage, error) {
	limit := boundedLimit(q.Limit, defaultUsageQueryLimit, MaxUsageQueryLimit)
	records, err := s.queryUsageRecords(ctx, q, limit+1)
	if err != nil {
		return UsagePage{}, err
	}
	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	return UsagePage{Records: records, HasMore: hasMore}, nil
}

// queryUsageRecords applies the shared filters and cursor to one bounded read.
// limit is already capped by the caller; the page read asks for one extra row
// while the ordinary read asks for exactly its limit.
func (s *Store) queryUsageRecords(ctx context.Context, q UsageQuery, limit int) ([]UsageRecord, error) {
	var (
		where []string
		args  []any
	)
	where, args = appendTimeBounds(where, args, "observed_at", q.Since, q.Until)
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
	if q.Outcome != "" {
		where = append(where, "outcome = ?")
		args = append(args, string(q.Outcome))
	}
	if q.ErrorClass != "" {
		where = append(where, "error_class = ?")
		args = append(args, string(q.ErrorClass))
	}
	if len(q.DecisionIDs) > 0 {
		where = append(where, "decision_id IN ("+placeholders(len(q.DecisionIDs))+")")
		for _, id := range q.DecisionIDs {
			args = append(args, id)
		}
	}
	if len(q.RequestIDs) > 0 {
		where = append(where, "request_id IN ("+placeholders(len(q.RequestIDs))+")")
		for _, id := range q.RequestIDs {
			args = append(args, id)
		}
	}
	if q.HasCursor {
		where = append(where, "(observed_at < ? OR (observed_at = ? AND id < ?))")
		cursorTime := ts(q.CursorObservedAt)
		args = append(args, cursorTime, cursorTime, q.CursorID)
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
	limit := boundedLimit(q.Limit, defaultUsageAnalysisLimit, MaxUsageAnalysisLimit)
	var (
		where []string
		args  []any
	)
	where, args = appendTimeBounds(where, args, "observed_at", q.Since, q.Until)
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
	limit := boundedLimit(q.Limit, defaultUsageQueryLimit, MaxUsageQueryLimit)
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
	where, args = appendTimeBounds(where, args, "observed_at", q.Since, q.Until)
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

// placeholders builds the "?,?,?" list of a SQL IN clause.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
