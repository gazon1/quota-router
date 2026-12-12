// Usage event ingestion: one request/outcome event per row, duplicate
// detection and the conflict records that keep a disagreement visible.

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
	"time"

	sqlite3 "modernc.org/sqlite"

	"github.com/gazon1/quota-router/internal/store/sqlc"
)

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
			    stream_state, ttft_ms, latency_ms, decision_id, admission_attempt_id, observed_at, observed_at_reported, received_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (request_id, attempt) DO NOTHING`,
			nullString(u.RequestID), u.Attempt, u.EventID, u.SchemaVersion,
			u.Provider, nullString(u.Model), nullString(u.TaskClass), nullString(string(u.RouteSource)),
			u.InputTokens, nullString(string(u.InputProvenance)),
			u.OutputTokens, nullString(string(u.OutputProvenance)),
			u.Source, u.Outcome, nullString(string(u.ErrorClass)), nullString(string(u.StreamState)),
			u.TTFTMS, u.LatencyMS, nullString(u.DecisionID), nullString(u.AdmissionAttemptID),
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
		existing, err := s.usageRecordByIdentity(ctx, tx, u.RequestID, u.Attempt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				conflict = ErrUsageConflict
				return nil
			}
			return classify(err)
		}
		if !comparableUsage(existing) {
			// A stored row this store cannot read back is not comparable, so it
			// cannot be called identical either.
			conflict = ErrUsageConflict
			return nil
		}
		diffs := usageDiffs(existing, u, observedAtSet)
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

// usageRecordByIdentity reads the stored event of one attempt. The lookup is
// a typed generated query and runs inside the caller's transaction, so the
// comparison sees the same rows the insert saw.
func (s *Store) usageRecordByIdentity(ctx context.Context, tx *sql.Tx, requestID string, attempt int) (UsageRecord, error) {
	row, err := s.q.WithTx(tx).GetUsageRecordByIdentity(ctx, sqlc.GetUsageRecordByIdentityParams{
		RequestID: &requestID,
		Attempt:   int64(attempt),
	})
	if err != nil {
		return UsageRecord{}, err
	}
	return usageRecordFromRow(row)
}

// usageRecordFromRow turns a stored row into the domain record. A nullable
// column stays absent: it is never turned into a zero or a placeholder.
func usageRecordFromRow(row sqlc.GetUsageRecordByIdentityRow) (UsageRecord, error) {
	u := UsageRecord{
		RequestID:          derefString(row.RequestID),
		Attempt:            int(row.Attempt),
		EventID:            derefString(row.EventID),
		SchemaVersion:      int(row.SchemaVersion),
		Provider:           row.Provider,
		Model:              derefString(row.Model),
		TaskClass:          derefString(row.TaskClass),
		RouteSource:        RouteSource(derefString(row.RouteSource)),
		InputTokens:        intFromInt64(row.InputTokens),
		InputProvenance:    TokenProvenance(derefString(row.InputProvenance)),
		OutputTokens:       intFromInt64(row.OutputTokens),
		OutputProvenance:   TokenProvenance(derefString(row.OutputProvenance)),
		Source:             row.Source,
		Outcome:            Outcome(row.Outcome),
		ErrorClass:         ErrorClass(derefString(row.ErrorClass)),
		StreamState:        StreamState(derefString(row.StreamState)),
		TTFTMS:             row.TtftMs,
		LatencyMS:          row.LatencyMs,
		DecisionID:         derefString(row.DecisionID),
		AdmissionAttemptID: derefString(row.AdmissionAttemptID),
		ObservedAtReported: row.ObservedAtReported == 1,
	}
	var err error
	if u.ObservedAt, err = parseTS(row.ObservedAt); err != nil {
		return UsageRecord{}, err
	}
	if u.ReceivedAt, err = parseTS(row.ReceivedAt); err != nil {
		return UsageRecord{}, err
	}
	return u, nil
}

// comparableUsage reports whether a stored row can be compared with an
// incoming report. A row this store cannot read back is not comparable, so it
// cannot be called identical either.
func comparableUsage(u UsageRecord) bool {
	return u.Provider != "" && u.Source != "" && u.Outcome != ""
}

// usageDiffs compares the stored event with the incoming one and reports the
// fields they disagree on. A redelivered event with identical content leaves
// the stored attempt alone and produces no diff; the same event id reused for
// different content is a conflict, not a retry, and each differing field is
// reported so the disagreement can be kept.
//
// observedAtSet reports whether the reporter supplied an observation timestamp;
// a redelivery that omitted it carries server-stamped arrival bookkeeping, not
// event content, so it must not conflict on that alone.
//
// The comparison is pure: it reads no database and decides nothing but the
// fields the two events disagree on.
func usageDiffs(existing, incoming UsageRecord, observedAtSet bool) []conflictDiff {
	var diffs []conflictDiff
	add := func(field, original, incomingText string, originalProv, incomingProv TokenProvenance) {
		diffs = append(diffs, conflictDiff{
			field:              field,
			originalValue:      original,
			originalProvenance: originalProv,
			incomingValue:      incomingText,
			incomingProvenance: incomingProv,
		})
	}
	if existing.Provider != incoming.Provider {
		add("provider", existing.Provider, incoming.Provider, "", "")
	}
	if existing.SchemaVersion != incoming.SchemaVersion {
		// Two events of one identity that speak different versions are not the
		// same event: the fields mean different things, so a duplicate must not
		// swallow the difference.
		add("schema_version", strconv.Itoa(existing.SchemaVersion), strconv.Itoa(incoming.SchemaVersion), "", "")
	}
	if existing.Model != incoming.Model {
		add("model", existing.Model, incoming.Model, "", "")
	}
	if existing.TaskClass != incoming.TaskClass {
		add("task_class", existing.TaskClass, incoming.TaskClass, "", "")
	}
	if existing.RouteSource != incoming.RouteSource {
		add("route_source", string(existing.RouteSource), string(incoming.RouteSource), "", "")
	}
	if !intValueEqual(existing.InputTokens, incoming.InputTokens) {
		add("input_tokens", countText(existing.InputTokens), countText(incoming.InputTokens),
			existing.InputProvenance, incoming.InputProvenance)
	}
	if !intValueEqual(existing.OutputTokens, incoming.OutputTokens) {
		add("output_tokens", countText(existing.OutputTokens), countText(incoming.OutputTokens),
			existing.OutputProvenance, incoming.OutputProvenance)
	}
	if existing.InputProvenance != incoming.InputProvenance {
		add("input_provenance", string(existing.InputProvenance), string(incoming.InputProvenance), "", "")
	}
	if existing.OutputProvenance != incoming.OutputProvenance {
		add("output_provenance", string(existing.OutputProvenance), string(incoming.OutputProvenance), "", "")
	}
	if existing.Source != incoming.Source {
		add("source", existing.Source, incoming.Source, "", "")
	}
	if existing.Outcome != incoming.Outcome {
		add("outcome", string(existing.Outcome), string(incoming.Outcome), "", "")
	}
	if existing.ErrorClass != incoming.ErrorClass {
		add("error_class", string(existing.ErrorClass), string(incoming.ErrorClass), "", "")
	}
	if existing.StreamState != incoming.StreamState {
		add("stream_state", string(existing.StreamState), string(incoming.StreamState), "", "")
	}
	if !intValueEqualInt64(existing.TTFTMS, incoming.TTFTMS) {
		add("ttft_ms", msText(existing.TTFTMS), msText(incoming.TTFTMS), "", "")
	}
	if !intValueEqualInt64(existing.LatencyMS, incoming.LatencyMS) {
		add("latency_ms", msText(existing.LatencyMS), msText(incoming.LatencyMS), "", "")
	}
	if existing.DecisionID != incoming.DecisionID {
		add("decision_id", existing.DecisionID, incoming.DecisionID, "", "")
	}
	if existing.AdmissionAttemptID != incoming.AdmissionAttemptID {
		add("admission_attempt_id", existing.AdmissionAttemptID, incoming.AdmissionAttemptID, "", "")
	}
	if observedAtSet {
		if !existing.ObservedAt.Equal(incoming.ObservedAt) {
			add("observed_at", ts(existing.ObservedAt), ts(incoming.ObservedAt), "", "")
		}
		// The origin of the timestamp is part of the event: the same instant
		// observed by the source and stamped by this installation are two
		// different claims, so they disagree.
		if existing.ObservedAtReported != incoming.ObservedAtReported {
			add("observed_at_reported", timestampOrigin(existing.ObservedAtReported),
				timestampOrigin(incoming.ObservedAtReported), "", "")
		}
	}
	return diffs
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

// derefString reads an optional stored column: an absent value is the empty
// string, never a placeholder.
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// intFromInt64 turns an optional stored count into the domain count. An absent
// count stays absent: it is unknown, not zero.
func intFromInt64(v *int64) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}
