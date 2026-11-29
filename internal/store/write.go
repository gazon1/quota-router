// Writes, latest-state reads and retention.
//
// Every write is explicit SQL in one transaction, so a snapshot and its windows
// land together or not at all. A failed write returns the classified error and
// changes nothing: callers keep their in-memory state and must not overwrite it
// with a partial read.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	sqlite3 "modernc.org/sqlite"

	"github.com/gazon1/quota-router/internal/store/sqlc"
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

// SaveUsageRecord appends one request/outcome event. A report for an attempt
// that is already stored is ignored when the event content is identical, so a
// retried report does not double-count tokens; a retry is a different attempt
// and gets its own row. An empty outcome is stored as UNKNOWN and attempt 0 as
// the first attempt, because neither is a value this store may invent. Reusing
// an event identity for different content is ErrUsageConflict, not an
// overwrite: the stored observation stays as it is, and the disagreement is
// kept as a conflict record so both sides remain visible.
//
// A caller that counts what it stored asks SaveUsageRecordInserted, which
// says whether a row was actually written.
func (s *Store) SaveUsageRecord(ctx context.Context, u UsageRecord) error {
	_, err := s.SaveUsageRecordInserted(ctx, u)
	return err
}

// SaveUsageRecordInserted appends one request/outcome event and reports
// whether a row was written.
//
// The report is false for a redelivery of an already stored attempt: nothing
// was written, so nothing may be counted again. It is false with an error
// when the write failed or the identity carries conflicting content.
func (s *Store) SaveUsageRecordInserted(ctx context.Context, u UsageRecord) (bool, error) {
	if u.Attempt == 0 {
		u.Attempt = 1
	}
	if u.Outcome == "" {
		u.Outcome = OutcomeUnknown
	}
	// The store owns the schema version: a report cannot put an event under a
	// version this build does not speak. A stored event of another version is
	// therefore a disagreement, not a duplicate.
	u.SchemaVersion = EventSchemaVersion
	observedAtSet := u.ObservedAtReported
	if u.ObservedAt.IsZero() {
		u.ObservedAt = time.Now().UTC()
	}
	if u.ReceivedAt.IsZero() {
		u.ReceivedAt = time.Now().UTC()
	}
	// The store owns the event identity: the id is derived from the attempt,
	// never taken from the report, so two reports of one attempt cannot name
	// two different events.
	u.EventID = eventID(u.RequestID, u.Attempt)
	if err := u.Validate(); err != nil {
		return false, fmt.Errorf("usage record: %w", err)
	}
	// The conflict is written in the same transaction as the failed insert, so
	// the caller is told about the conflict only after the record of it is
	// durable. The error itself is returned after the commit: the transaction
	// helper rolls back on an error, and a rolled-back conflict would be no
	// conflict at all.
	var conflict error
	inserted := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO usage_records
			   (request_id, attempt, event_id, schema_version, provider, model, task_class, route_source,
			    input_tokens, input_provenance, output_tokens, output_provenance, source, outcome, error_class,
			    stream_state, ttft_ms, latency_ms, decision_id, observed_at, observed_at_reported, received_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (request_id, attempt) DO NOTHING`,
			nullString(u.RequestID), u.Attempt, u.EventID, u.SchemaVersion,
			u.Provider, nullString(u.Model), nullString(u.TaskClass), nullString(string(u.RouteSource)),
			u.InputTokens, nullString(string(u.InputProvenance)),
			u.OutputTokens, nullString(string(u.OutputProvenance)),
			u.Source, u.Outcome, nullString(string(u.ErrorClass)), nullString(string(u.StreamState)),
			u.TTFTMS, u.LatencyMS, nullString(u.DecisionID),
			ts(u.ObservedAt), u.ObservedAtReported, ts(u.ReceivedAt))
		if err != nil {
			return classify(err)
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if rows > 0 {
			inserted = true
			return nil
		}
		// The attempt identity was taken by an earlier report. The same
		// event redelivered is a no-op; the same identity carrying different
		// content is a conflicting reuse and is kept, not overwritten.
		diffs, err := usageDiffs(ctx, tx, u, observedAtSet)
		if err != nil {
			if errors.Is(err, ErrUsageConflict) {
				conflict = ErrUsageConflict
				return nil
			}
			return err
		}
		if len(diffs) == 0 {
			return nil
		}
		truncated, err := recordConflicts(ctx, tx, u, diffs)
		if err != nil {
			return err
		}
		if truncated {
			// The report was a conflict, but the history of this event is
			// full: say so instead of dropping the disagreement in silence.
			conflict = errors.Join(ErrUsageConflict, ErrUsageConflictTruncated)
			return nil
		}
		conflict = ErrUsageConflict
		return nil
	})
	if err != nil {
		return false, err
	}
	return inserted, conflict
}

// EventSchemaVersion versions the canonical request/outcome event contract. A
// stored event carries the version it was written with, so a reader can tell
// which shape it sees.
const EventSchemaVersion = 1

// eventID derives the stable id of an event from its identity. The same
// request and attempt always produce the same id, and the id reveals neither
// the request id nor anything about the request content.
func eventID(requestID string, attempt int) string {
	if requestID == "" {
		// Without a request id there is no stable identity to derive from.
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", requestID, attempt)))
	return hex.EncodeToString(sum[:])[:32]
}

// usageEventIDFunc is the SQL name of the helper the migration uses to give
// legacy rows an event id. SQLite has no hashing function, so the id is
// computed in Go and registered with the driver: the migration and the store
// therefore derive the same id for the same identity.
const usageEventIDFunc = "usage_event_id"

func init() {
	// The driver's function registry is global and one-shot. A second
	// registration of the same name is an error, and there is nothing to
	// recover from: the helper is registered once, before any connection
	// exists.
	_ = sqlite3.RegisterDeterministicScalarFunction(usageEventIDFunc, 2,
		func(_ *sqlite3.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) != 2 {
				return nil, fmt.Errorf("%s takes two arguments", usageEventIDFunc)
			}
			requestID, _ := args[0].(string)
			attempt, ok := args[1].(int64)
			if !ok {
				return nil, fmt.Errorf("%s attempt must be an integer", usageEventIDFunc)
			}
			return eventID(requestID, int(attempt)), nil
		})
}

// usageDiffs decides what a skipped duplicate means and, when the two reports
// disagree, which fields they disagree on. A redelivered event with identical
// content leaves the stored attempt alone and produces no diff; the same event
// id reused for different content is a conflict, not a retry, and each
// differing field is reported so the disagreement can be kept.
//
// observedAtSet reports whether the reporter supplied an observation timestamp;
// a redelivery that omitted it carries server-stamped arrival bookkeeping, not
// event content, so it must not conflict on that alone.
func usageDiffs(ctx context.Context, tx *sql.Tx, u UsageRecord, observedAtSet bool) ([]conflictDiff, error) {
	existing, err := usageRecordByIdentity(ctx, tx, u.RequestID, u.Attempt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUsageConflict
		}
		return nil, classify(err)
	}
	if existing.Provider == "" || existing.Source == "" || existing.Outcome == "" {
		// A stored row this store cannot read back is not comparable, so it
		// cannot be called identical either.
		return nil, ErrUsageConflict
	}
	var diffs []conflictDiff
	add := func(field, original, incoming string, originalProv, incomingProv TokenProvenance) {
		diffs = append(diffs, conflictDiff{
			field:              field,
			originalValue:      original,
			originalProvenance: originalProv,
			incomingValue:      incoming,
			incomingProvenance: incomingProv,
		})
	}
	if existing.Provider != u.Provider {
		add("provider", existing.Provider, u.Provider, "", "")
	}
	if existing.SchemaVersion != u.SchemaVersion {
		// Two events of one identity that speak different versions are not the
		// same event: the fields mean different things, so a duplicate must not
		// swallow the difference.
		add("schema_version", strconv.Itoa(existing.SchemaVersion), strconv.Itoa(u.SchemaVersion), "", "")
	}
	if existing.Model != u.Model {
		add("model", existing.Model, u.Model, "", "")
	}
	if existing.TaskClass != u.TaskClass {
		add("task_class", existing.TaskClass, u.TaskClass, "", "")
	}
	if existing.RouteSource != u.RouteSource {
		add("route_source", string(existing.RouteSource), string(u.RouteSource), "", "")
	}
	if !intValueEqual(existing.InputTokens, u.InputTokens) {
		add("input_tokens", countText(existing.InputTokens), countText(u.InputTokens),
			existing.InputProvenance, u.InputProvenance)
	}
	if !intValueEqual(existing.OutputTokens, u.OutputTokens) {
		add("output_tokens", countText(existing.OutputTokens), countText(u.OutputTokens),
			existing.OutputProvenance, u.OutputProvenance)
	}
	if existing.InputProvenance != u.InputProvenance {
		add("input_provenance", string(existing.InputProvenance), string(u.InputProvenance), "", "")
	}
	if existing.OutputProvenance != u.OutputProvenance {
		add("output_provenance", string(existing.OutputProvenance), string(u.OutputProvenance), "", "")
	}
	if existing.Source != u.Source {
		add("source", existing.Source, u.Source, "", "")
	}
	if existing.Outcome != u.Outcome {
		add("outcome", string(existing.Outcome), string(u.Outcome), "", "")
	}
	if existing.ErrorClass != u.ErrorClass {
		add("error_class", string(existing.ErrorClass), string(u.ErrorClass), "", "")
	}
	if existing.StreamState != u.StreamState {
		add("stream_state", string(existing.StreamState), string(u.StreamState), "", "")
	}
	if !intValueEqualInt64(existing.TTFTMS, u.TTFTMS) {
		add("ttft_ms", msText(existing.TTFTMS), msText(u.TTFTMS), "", "")
	}
	if !intValueEqualInt64(existing.LatencyMS, u.LatencyMS) {
		add("latency_ms", msText(existing.LatencyMS), msText(u.LatencyMS), "", "")
	}
	if existing.DecisionID != u.DecisionID {
		add("decision_id", existing.DecisionID, u.DecisionID, "", "")
	}
	if observedAtSet {
		if !existing.ObservedAt.Equal(u.ObservedAt) {
			add("observed_at", ts(existing.ObservedAt), ts(u.ObservedAt), "", "")
		}
		// The origin of the timestamp is part of the event: the same instant
		// observed by the source and stamped by this installation are two
		// different claims, so they disagree.
		if existing.ObservedAtReported != u.ObservedAtReported {
			add("observed_at_reported", timestampOrigin(existing.ObservedAtReported),
				timestampOrigin(u.ObservedAtReported), "", "")
		}
	}
	return diffs, nil
}

// timestampOrigin names where an observation timestamp came from.
func timestampOrigin(reported bool) string {
	if reported {
		return "reported"
	}
	return "server_stamped"
}

// conflictDiff is one field the two reports disagreed on.
type conflictDiff struct {
	field              string
	originalValue      string
	originalProvenance TokenProvenance
	incomingValue      string
	incomingProvenance TokenProvenance
}

// maxConflictReportsPerEvent bounds how many distinct conflicting reports one
// event identity keeps. The bound is on reports, not on fields: every field a
// kept report disagrees on is kept, and a report that does not fit is said to
// be dropped rather than silently truncated.
const maxConflictReportsPerEvent = 8

// recordConflicts keeps the disagreement. Only the field name and the two
// values are stored: a conflict is not a place for the report that caused it,
// so no provider payload, prompt or transcript can reach this table.
//
// It reports whether the report was dropped because the history of the event
// is full.
func recordConflicts(ctx context.Context, tx *sql.Tx, u UsageRecord, diffs []conflictDiff) (bool, error) {
	reportID := conflictReportID(diffs)
	var reports int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT report_id) FROM usage_conflicts WHERE request_id = ? AND attempt = ?`,
		u.RequestID, u.Attempt).Scan(&reports); err != nil {
		return false, classify(err)
	}
	var known int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_conflicts WHERE request_id = ? AND attempt = ? AND report_id = ?`,
		u.RequestID, u.Attempt, reportID).Scan(&known); err != nil {
		return false, classify(err)
	}
	if known == 0 && reports >= maxConflictReportsPerEvent {
		return true, nil
	}
	for _, d := range diffs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO usage_conflicts
			   (request_id, attempt, report_id, field, original_value, original_provenance,
			    incoming_value, incoming_provenance, source, observed_at, received_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (request_id, attempt, field, incoming_value) DO NOTHING`,
			u.RequestID, u.Attempt, reportID, d.field, d.originalValue, nullString(string(d.originalProvenance)),
			d.incomingValue, nullString(string(d.incomingProvenance)),
			u.Source, ts(u.ObservedAt), ts(u.ReceivedAt)); err != nil {
			return false, classify(err)
		}
	}
	return false, nil
}

// conflictReportID is the identity of one conflicting report: the fields it
// disagrees on and the values it claims. The same report redelivered has the
// same id, so a retransmission does not count as another report.
//
// The parts are length-prefixed instead of joined with a delimiter: a value may
// contain any character, so a joined form could give two different
// disagreements the same id, and that id decides both the deduplication and the
// bound on the history.
func conflictReportID(diffs []conflictDiff) string {
	sorted := append([]conflictDiff(nil), diffs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].field < sorted[j].field })
	sum := sha256.New()
	var length [8]byte
	for _, d := range sorted {
		for _, part := range []string{
			d.field, d.originalValue, string(d.originalProvenance),
			d.incomingValue, string(d.incomingProvenance),
		} {
			binary.BigEndian.PutUint64(length[:], uint64(len(part)))
			sum.Write(length[:])
			sum.Write([]byte(part))
		}
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

// countText renders an optional count for a conflict record. An absent count
// is the empty string, never a zero.
func countText(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// msText renders an optional measurement for a conflict record.
func msText(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}

// usageColumns is the column list of one stored event, in the order
// scanUsageRecord reads it.
const usageColumns = `request_id, attempt, event_id, schema_version, provider, model, task_class, route_source,
	input_tokens, input_provenance, output_tokens, output_provenance, source, outcome, error_class,
	stream_state, ttft_ms, latency_ms, decision_id, observed_at, observed_at_reported, received_at`

// usageRecordByIdentity reads the stored event of one attempt.
func usageRecordByIdentity(ctx context.Context, tx *sql.Tx, requestID string, attempt int) (UsageRecord, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+usageColumns+` FROM usage_records WHERE request_id = ? AND attempt = ?`,
		requestID, attempt)
	return scanUsageRecord(row)
}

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

// intValueEqual compares optional counts without dereferencing a nil: an absent
// count is unknown, not zero, and must not match a reported zero.
func intValueEqual(a, b *int) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
}

// intValueEqualInt64 is intValueEqual for the millisecond measurements.
func intValueEqualInt64(a, b *int64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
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

// Retention bounds history. Zero disables pruning for that table. The latest row
// per provider (or overall, for usage) is always kept, so cleanup can never
// remove the state routing depends on.
type Retention struct {
	QuotaSnapshots   time.Duration
	ProviderHealth   time.Duration
	UsageRecords     time.Duration
	RoutingDecisions time.Duration
}

// maxUsageRetention is the hard upper bound on how long request/outcome events
// are kept. A configured age above it is clamped here, so storage stays bounded
// even when the configuration asks for more history than the controller holds.
const maxUsageRetention = 365 * 24 * time.Hour

// performanceSessionTTL is how long a performance hysteresis row survives
// without being touched. It bounds the table: a row nobody updated for a week
// describes a session nobody is using.
const performanceSessionTTL = 7 * 24 * time.Hour

// pruneBatch is how many rows one cleanup statement deletes, and
// maxPruneBatches bounds how many batches one run performs. Pruning in batches
// keeps each statement short: a cleanup that ran as one huge delete would hold
// the write lock long enough to make a request wait for it.
//
// Each batch is its own transaction, so the write lock is released between
// batches (see deleteBatched).
//
// They are variables so a test can lower the bound and observe it; the
// production values are the ones below.
var (
	pruneBatch      = 1000
	maxPruneBatches = 100
)

// Prune deletes rows older than the retention bounds, keeping the rows that
// matter even when they are older than the bound. It returns the deleted counts.
//
// The spared rows are the ones sparedPerProvider names: the newest observation
// per provider and the rows of the provider's highest committed cycle. An
// out-of-order write, or a provider that answers with a cached observation,
// cannot make cleanup delete the state routing depends on.
//
// The small tables are pruned in one transaction, because the rows that are
// spared and the rows that go are decided together. The high-volume tables are
// pruned in bounded batches, each in its own transaction: SQLite holds the write
// lock until a transaction commits, so batches inside one transaction would
// hold it for the whole run and make incoming writes wait for it.
func (s *Store) Prune(ctx context.Context, r Retention, now time.Time) (deleted map[string]int64, err error) {
	deleted = map[string]int64{}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		// Expired affinity is not history kept by a retention bound: its own TTL
		// is what says it stopped meaning anything, so it goes regardless of the
		// configured ages. Readers already refuse it; this only stops the table
		// from growing with sessions nobody released. Reported only when rows
		// actually went, so a zero-retention run still reports nothing deleted.
		res, err := tx.ExecContext(ctx, `DELETE FROM session_affinity WHERE expires_at <= ?`, ts(now))
		if err != nil {
			return classify(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if n > 0 {
			deleted["session_affinity"] = n
		}

		// The performance hysteresis state belongs to a live session. A row
		// nobody touched for a week describes a session nobody is using, so it
		// goes with a fixed bound: it is not history, and no operator has to
		// configure its age.
		res, err = tx.ExecContext(ctx, `DELETE FROM performance_sessions WHERE updated_at < ?`, ts(now.Add(-performanceSessionTTL)))
		if err != nil {
			return classify(err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		if n > 0 {
			deleted["performance_sessions"] = n
		}

		for _, p := range []struct {
			table string
			age   time.Duration
			stmt  string
		}{
			// quota_windows go with their snapshot through ON DELETE CASCADE.
			// The spared ids are materialized: inside a DELETE the window
			// function would otherwise be re-evaluated as rows disappear, and
			// a later row would take the top rank and be spared too.
			{"quota_snapshots", r.QuotaSnapshots,
				"WITH spared AS MATERIALIZED (" + sparedPerProvider("quota_snapshots") + ") " +
					"DELETE FROM quota_snapshots WHERE observed_at < ? AND id NOT IN (SELECT id FROM spared)"},
			{"provider_health", r.ProviderHealth,
				"WITH spared AS MATERIALIZED (" + sparedPerProvider("provider_health") + ") " +
					"DELETE FROM provider_health WHERE observed_at < ? AND id NOT IN (SELECT id FROM spared)"},
		} {
			if p.age <= 0 {
				continue
			}
			res, err := tx.ExecContext(ctx, p.stmt, ts(now.Add(-p.age)))
			if err != nil {
				return classify(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return classify(err)
			}
			deleted[p.table] = n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The two high-volume tables are pruned in bounded batches, and the
	// event table's age is clamped to the hard upper bound.
	if age := r.UsageRecords; age > 0 {
		if age > maxUsageRetention {
			age = maxUsageRetention
		}
		n, err := s.deleteBatched(ctx, "usage_records", "observed_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["usage_records"] = n
		// The conflicts belong to the events: they go when the event they
		// are about is gone, not when the conflicting report ages out. A
		// conflict whose event survived stays readable, and a conflict
		// never outlives the observation it is about.
		n, err = s.deleteBatched(ctx, "usage_conflicts",
			`NOT EXISTS (SELECT 1 FROM usage_records u
			            WHERE u.request_id = usage_conflicts.request_id
			              AND u.attempt = usage_conflicts.attempt)`)
		if err != nil {
			return nil, err
		}
		deleted["usage_conflicts"] = n
	}
	if age := r.RoutingDecisions; age > 0 {
		n, err := s.deleteBatched(ctx, "routing_decisions", "created_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["routing_decisions"] = n
		// Shadow evaluations are routing history as well: they age out with
		// the decisions they belong to, so a report never mixes evaluations
		// of a configuration that is no longer stored.
		n, err = s.deleteBatched(ctx, "shadow_decisions", "created_at < ?", ts(now.Add(-age)))
		if err != nil {
			return nil, err
		}
		deleted["shadow_decisions"] = n
	}
	return deleted, nil
}

// deleteBatched removes the rows a predicate selects, at most pruneBatch rows
// per statement and maxPruneBatches statements per run. The run is bounded, so
// cleanup cannot grow without limit; whatever is left is removed by the next
// run.
//
// Every batch is its own transaction. SQLite holds the write lock until the
// transaction commits, so batches that shared one transaction would keep the
// lock for the whole run and make an incoming report wait for all of it; a
// transaction per batch releases the lock between batches, and a report that
// arrives meanwhile is stored instead of queued behind the whole cleanup.
func (s *Store) deleteBatched(ctx context.Context, table, where string, args ...any) (int64, error) {
	stmt := `DELETE FROM ` + table + ` WHERE id IN (SELECT id FROM ` + table + ` WHERE ` + where + ` LIMIT ?)`
	params := make([]any, 0, len(args)+1)
	params = append(params, args...)
	params = append(params, int64(pruneBatch))
	var total int64
	for i := 0; i < maxPruneBatches; i++ {
		var n int64
		err := s.tx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, stmt, params...)
			if err != nil {
				return classify(err)
			}
			n, err = res.RowsAffected()
			return classify(err)
		})
		if err != nil {
			return 0, err
		}
		total += n
		if n < int64(pruneBatch) {
			break
		}
	}
	return total, nil
}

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

// newestPerProvider is the one row per provider that the latest readers
// return: the newest observation, ties broken by the highest id. These readers
// are diagnostics about observations, so they order by observed_at even when a
// later cycle carries an earlier observation.
func newestPerProvider(table string) string {
	ranked := "(SELECT id, ROW_NUMBER() OVER (PARTITION BY provider ORDER BY observed_at DESC, id DESC) rn FROM " + table + ")"
	return "id IN (SELECT id FROM " + ranked + " WHERE rn = 1)"
}

// sparedPerProvider is the set of rows retention keeps whatever their age.
//
// Two of them can be the row that matters:
//
//   - the newest observation per provider, the row the latest readers return;
//   - the rows of the provider's highest committed cycle, because that cycle is
//     the one routing reads.
//
// The cycle is the unit of consistency: a provider that answers with a cached
// observation gets a later cycle whose observation is dated earlier, and a
// retention that spared only the newest observation would delete the snapshot
// of the cycle that is actually current. poll_state still points at that
// cycle, so PollCycles would find no snapshot for it and drop the provider
// from routing for no reason. Both rows are spared, so pruning can never
// delete what routing depends on.
func sparedPerProvider(table string) string {
	ranked := "(SELECT id, ROW_NUMBER() OVER (PARTITION BY provider ORDER BY observed_at DESC, id DESC) rn FROM " + table + ")"
	return "SELECT id FROM " + ranked + " WHERE rn = 1" +
		" UNION SELECT id FROM " + table +
		" WHERE poll_cycle_id IS NOT NULL AND poll_cycle_id = (SELECT MAX(c.poll_cycle_id) FROM " + table +
		" c WHERE c.provider = " + table + ".provider)"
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
	var affinityExpiresAt *string
	if r.AffinityExpiresAt != nil && !r.AffinityExpiresAt.IsZero() {
		v := ts(*r.AffinityExpiresAt)
		affinityExpiresAt = &v
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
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
	})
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
			    requested_alias, requested_provider, suggested_alias, suggested_provider,
			    live_alias, live_provider, reason_code, reason, status, status_reason,
			    snapshot_at, payload, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (shadow_id) DO NOTHING`,
			r.ShadowID, nullString(r.DecisionID), r.SessionID, r.PolicyVersion, r.ConfigFingerprint,
			nullString(r.TaskClass), nullString(r.RequestedAlias), nullString(r.RequestedProvider),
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
		_, err := tx.ExecContext(ctx,
			`INSERT INTO session_affinity (session_id, alias, created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (session_id) DO UPDATE SET
			   alias = excluded.alias,
			   updated_at = excluded.updated_at,
			   expires_at = excluded.expires_at`,
			a.SessionID, a.Alias, ts(a.CreatedAt), ts(a.UpdatedAt), ts(a.ExpiresAt))
		return classify(err)
	})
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
