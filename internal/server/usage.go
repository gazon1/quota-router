// Request-usage ingestion: one report is one attempt of one request, and the
// store deduplicates on (request_id, attempt).
//
// The body is a closed set of fields and unknown ones are rejected rather than
// ignored, so a caller cannot slip a prompt or a conversation history through a
// report and have it silently dropped — it fails instead. Nothing in the body
// is logged or echoed back.
package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// UsageSink persists one attempt. store.Store implements it.
//
// The sink says whether the report became a new stored observation: a
// redelivery of an already stored attempt is a success that wrote nothing, so
// the caller must not count it twice.
type UsageSink interface {
	SaveUsageRecordInserted(ctx context.Context, u store.UsageRecord) (bool, error)
}

// maxUsageBody bounds one report. A usage record is a few hundred bytes; the
// limit exists so an unterminated body cannot hold a connection open.
const maxUsageBody = 64 << 10

// usageReport is the wire form. Pointers keep "not supplied" distinct from a
// reported zero, so a missing token count is stored as NULL rather than 0.
//
// Every field is optional except the ones the schema cannot do without
// (provider, source). The body is a closed set: an unknown field is rejected
// rather than ignored, so a report cannot slip a prompt through.
type usageReport struct {
	RequestID    string `json:"request_id"`
	Attempt      int    `json:"attempt"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	TaskClass    string `json:"task_class"`
	RouteSource  string `json:"route_source"`
	InputTokens  *int   `json:"input_tokens"`
	OutputTokens *int   `json:"output_tokens"`
	// Provenance is the row-level fallback for reporters that do not name a
	// channel per count. InputProvenance and OutputProvenance win over it.
	Provenance string `json:"provenance"`
	// InputProvenance and OutputProvenance say which channel produced the
	// matching count. A count without a provenance is rejected.
	InputProvenance  string `json:"input_provenance"`
	OutputProvenance string `json:"output_provenance"`
	Source           string `json:"source"`
	Outcome          string `json:"outcome"`
	ErrorClass       string `json:"error_class"`
	StreamState      string `json:"stream_state"`
	TTFTMS           *int64 `json:"ttft_ms"`
	LatencyMS        *int64 `json:"latency_ms"`
	DecisionID       string `json:"decision_id"`
	ObservedAt       string `json:"observed_at"`
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		// Without a token the route would be an unauthenticated write into the
		// database, so an unset token refuses every report.
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUsageBody))
	if err != nil {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, errorCodePayloadTooLarge, "report too large", false)
		return
	}
	var rep usageReport
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "malformed report: "+err.Error(), false)
		return
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "malformed report: unexpected content after JSON object", false)
		return
	}

	rec, err := rep.record(time.Now())
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, err.Error(), false)
		return
	}
	if s.usage == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "usage ingestion is not configured", false)
		return
	}
	inserted, err := s.usage.SaveUsageRecordInserted(r.Context(), rec)
	if err != nil {
		// A busy database is the caller's to retry, and the identity makes that
		// safe: the second report stores nothing. A reused event id for different
		// content is a conflict, not a retry of the same event.
		if errors.Is(err, store.ErrUsageConflict) {
			s.writeError(w, r, http.StatusConflict, errorCodeConflict, "usage event id already reported with different content", false)
			return
		}
		if errors.Is(err, store.ErrBusy) {
			s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "database busy, retry", true)
			return
		}
		s.log.ErrorContext(r.Context(), "persist usage record", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "could not store the report", false)
		return
	}
	// 202, not 201: a repeated report for an already-stored attempt writes
	// nothing and is still a success, so the caller need not tell them apart.
	//
	// Only a report that actually became a stored observation is counted: the
	// metrics must agree with what the database holds, so a redelivery cannot
	// inflate the token totals, the request count or the latency histogram.
	if inserted && s.metrics != nil {
		s.metrics.UsageReport(rec)
	}
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "recorded"})
}

// record converts the wire form. Missing values stay missing: no token count is
// invented, an absent outcome is UNKNOWN and an absent observed_at is the time
// the report arrived.
func (r usageReport) record(now time.Time) (store.UsageRecord, error) {
	var observedAt time.Time
	observedAtReported := r.ObservedAt != ""
	if observedAtReported {
		t, err := time.Parse(time.RFC3339Nano, r.ObservedAt)
		if err != nil {
			return store.UsageRecord{}, errors.New("observed_at must be RFC 3339")
		}
		observedAt = t
	}
	if observedAt.IsZero() {
		observedAt = now
	}
	taskClass := strings.TrimSpace(r.TaskClass)
	if taskClass != "" && !routing.TaskClass(taskClass).Known() {
		return store.UsageRecord{}, fmt.Errorf("task_class %q is not a known task class", taskClass)
	}
	inputProvenance, err := provenance("input", r.InputProvenance, r.Provenance, r.InputTokens != nil)
	if err != nil {
		return store.UsageRecord{}, err
	}
	outputProvenance, err := provenance("output", r.OutputProvenance, r.Provenance, r.OutputTokens != nil)
	if err != nil {
		return store.UsageRecord{}, err
	}
	rec := store.UsageRecord{
		RequestID:          strings.TrimSpace(r.RequestID),
		Attempt:            r.Attempt,
		Provider:           strings.TrimSpace(r.Provider),
		Model:              strings.TrimSpace(r.Model),
		TaskClass:          taskClass,
		RouteSource:        store.RouteSource(strings.TrimSpace(r.RouteSource)),
		InputTokens:        r.InputTokens,
		OutputTokens:       r.OutputTokens,
		InputProvenance:    inputProvenance,
		OutputProvenance:   outputProvenance,
		Source:             strings.TrimSpace(r.Source),
		Outcome:            store.Outcome(r.Outcome),
		ErrorClass:         store.ErrorClass(strings.TrimSpace(r.ErrorClass)),
		StreamState:        store.StreamState(strings.TrimSpace(r.StreamState)),
		TTFTMS:             r.TTFTMS,
		LatencyMS:          r.LatencyMS,
		DecisionID:         strings.TrimSpace(r.DecisionID),
		ObservedAt:         observedAt,
		ObservedAtReported: observedAtReported,
		ReceivedAt:         now,
	}
	if rec.Outcome == "" {
		rec.Outcome = store.OutcomeUnknown
	}
	if err := rec.Validate(); err != nil {
		return store.UsageRecord{}, err
	}
	return rec, nil
}

// provenance resolves the channel of a token count. The count's own provenance
// wins; the row-level value is the fallback for reporters that name one
// channel for the whole report.
//
// An unknown channel is rejected here, before any count is considered: a
// reporter that names a channel nobody can aggregate on has made a mistake,
// and dropping it silently would hide that. A known channel without a count is
// dropped instead: it names the channel of a number that was never observed,
// and keeping it would make the stored row claim a count it does not have.
func provenance(name, specific, fallback string, countPresent bool) (store.TokenProvenance, error) {
	value := strings.TrimSpace(specific)
	if value == "" {
		value = strings.TrimSpace(fallback)
	}
	if value == "" {
		return "", nil
	}
	p := store.TokenProvenance(value)
	if !p.Valid() {
		return "", fmt.Errorf("%s_provenance %q is not a documented provenance", name, value)
	}
	if !countPresent {
		return "", nil
	}
	return p, nil
}

// authorized compares the bearer token in constant time. An unconfigured token
// refuses every report: there is no unauthenticated mode.
func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return false
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(h[len(prefix):])), []byte(s.token)) == 1
}

// handleUsageList serves bounded request-attempt history. It reuses the typed
// store query and returns only the canonical telemetry fields.
func (s *Server) handleUsageList(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	reader := s.usageReader
	if reader == nil {
		if rr, ok := s.usage.(UsageReader); ok {
			reader = rr
		} else if rr, ok := s.store.(UsageReader); ok {
			reader = rr
		}
	}
	if reader == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "usage history is not configured", true)
		return
	}

	q, err := parseUsageQuery(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), false)
		return
	}

	effectiveLimit := q.Limit
	if effectiveLimit <= 0 {
		effectiveLimit = store.DefaultUsageQueryLimit
	}
	if effectiveLimit > store.MaxUsageQueryLimit {
		effectiveLimit = store.MaxUsageQueryLimit
	}

	q.Limit = effectiveLimit
	var (
		records []store.UsageRecord
		hasMore bool
	)
	if pageReader, ok := reader.(interface {
		QueryUsagePage(context.Context, store.UsageQuery) (store.UsagePage, error)
	}); ok {
		page, err := pageReader.QueryUsagePage(r.Context(), q)
		if err != nil {
			s.writeUsageReadError(w, r, err)
			return
		}
		records = page.Records
		hasMore = page.HasMore
	} else {
		// Keep the narrow UsageReader seam compatible for callers that only
		// read records. The real store uses QueryUsagePage so the row cap still
		// applies while the handler needs one lookahead row to set has-more.
		q.Limit = effectiveLimit + 1
		records, err = reader.QueryUsageRecords(r.Context(), q)
		if err != nil {
			s.writeUsageReadError(w, r, err)
			return
		}
		hasMore = len(records) > effectiveLimit
		if hasMore {
			records = records[:effectiveLimit]
		}
	}
	items := make([]usageItem, 0, len(records))
	for _, rec := range records {
		items = append(items, usageItemFromRecord(rec))
	}
	resp := map[string]any{
		"usage": items,
		"limit": effectiveLimit,
	}
	if hasMore && len(records) > 0 {
		last := records[len(records)-1]
		cursor := base64.RawURLEncoding.EncodeToString([]byte(store.UsageTimestamp(last.ObservedAt) + "|" + strconv.FormatInt(last.ID, 10)))
		resp["next_cursor"] = cursor
	}
	s.writeJSON(w, http.StatusOK, resp)
}

type usageItem struct {
	RequestID          string    `json:"request_id,omitempty"`
	Attempt            int       `json:"attempt,omitempty"`
	EventID            string    `json:"event_id,omitempty"`
	SchemaVersion      int       `json:"schema_version,omitempty"`
	Provider           string    `json:"provider"`
	Model              string    `json:"model,omitempty"`
	TaskClass          string    `json:"task_class,omitempty"`
	RouteSource        string    `json:"route_source,omitempty"`
	InputTokens        *int      `json:"input_tokens,omitempty"`
	InputProvenance    string    `json:"input_provenance,omitempty"`
	OutputTokens       *int      `json:"output_tokens,omitempty"`
	OutputProvenance   string    `json:"output_provenance,omitempty"`
	Source             string    `json:"source,omitempty"`
	Outcome            string    `json:"outcome"`
	ErrorClass         string    `json:"error_class,omitempty"`
	StreamState        string    `json:"stream_state,omitempty"`
	TTFTMS             *int64    `json:"ttft_ms,omitempty"`
	LatencyMS          *int64    `json:"latency_ms,omitempty"`
	DecisionID         string    `json:"decision_id,omitempty"`
	ObservedAt         time.Time `json:"observed_at"`
	ObservedAtReported bool      `json:"observed_at_reported,omitempty"`
	ReceivedAt         time.Time `json:"received_at"`
}

func usageItemFromRecord(rec store.UsageRecord) usageItem {
	outcome := string(rec.Outcome)
	if outcome == "" {
		outcome = string(store.OutcomeUnknown)
	}
	return usageItem{
		RequestID:          rec.RequestID,
		Attempt:            rec.Attempt,
		EventID:            rec.EventID,
		SchemaVersion:      rec.SchemaVersion,
		Provider:           rec.Provider,
		Model:              rec.Model,
		TaskClass:          rec.TaskClass,
		RouteSource:        string(rec.RouteSource),
		InputTokens:        rec.InputTokens,
		InputProvenance:    string(rec.InputProvenance),
		OutputTokens:       rec.OutputTokens,
		OutputProvenance:   string(rec.OutputProvenance),
		Source:             rec.Source,
		Outcome:            outcome,
		ErrorClass:         string(rec.ErrorClass),
		StreamState:        string(rec.StreamState),
		TTFTMS:             rec.TTFTMS,
		LatencyMS:          rec.LatencyMS,
		DecisionID:         rec.DecisionID,
		ObservedAt:         rec.ObservedAt,
		ObservedAtReported: rec.ObservedAtReported,
		ReceivedAt:         rec.ReceivedAt,
	}
}

func (s *Server) writeUsageReadError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrBusy) {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "database busy, retry", true)
		return
	}
	s.log.ErrorContext(r.Context(), "list usage records", "error", err)
	s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "could not read usage history", false)
}

func parseUsageQuery(r *http.Request) (store.UsageQuery, error) {
	v, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return store.UsageQuery{}, errors.New("invalid query string")
	}
	allowed := map[string]bool{
		"since": true, "until": true, "provider": true, "model": true, "alias": true,
		"task_class": true, "outcome": true, "error_class": true,
		"decision_id": true, "decision_ids": true, "request_id": true, "request_ids": true,
		"limit": true, "cursor": true,
	}
	for name, values := range v {
		if !allowed[name] {
			return store.UsageQuery{}, fmt.Errorf("unknown query parameter %q", name)
		}
		if len(values) != 1 {
			return store.UsageQuery{}, fmt.Errorf("query parameter %q must be specified once", name)
		}
	}
	q := store.UsageQuery{}

	parseTime := func(name string) (time.Time, error) {
		raw := strings.TrimSpace(v.Get(name))
		if raw == "" {
			return time.Time{}, nil
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t, err = time.Parse(time.RFC3339Nano, raw)
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("%s must be RFC 3339", name)
		}
		return t.UTC(), nil
	}
	since, err := parseTime("since")
	if err != nil {
		return q, err
	}
	until, err := parseTime("until")
	if err != nil {
		return q, err
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return q, errors.New("since must not be after until")
	}
	q.Since = since
	q.Until = until

	q.Provider = strings.TrimSpace(v.Get("provider"))
	model := strings.TrimSpace(v.Get("model"))
	alias := strings.TrimSpace(v.Get("alias"))
	if model != "" && alias != "" {
		return q, errors.New("model and alias cannot be used together")
	}
	if model == "" {
		model = alias
	}
	q.Model = model
	q.TaskClass = strings.TrimSpace(v.Get("task_class"))
	if q.TaskClass != "" && !routing.TaskClass(q.TaskClass).Known() {
		return q, fmt.Errorf("task_class %q is not a known task class", q.TaskClass)
	}
	if outcome := strings.TrimSpace(v.Get("outcome")); outcome != "" {
		o := store.Outcome(outcome)
		if !o.Valid() {
			return q, fmt.Errorf("outcome %q is not a known outcome", outcome)
		}
		q.Outcome = o
	}
	if ec := strings.TrimSpace(v.Get("error_class")); ec != "" {
		e := store.ErrorClass(ec)
		if !e.Valid() {
			return q, fmt.Errorf("error_class %q is not a known error class", ec)
		}
		q.ErrorClass = e
	}
	if did := strings.TrimSpace(v.Get("decision_id")); did != "" {
		if strings.TrimSpace(v.Get("decision_ids")) != "" {
			return q, errors.New("decision_id and decision_ids cannot be used together")
		}
		q.DecisionIDs = []string{did}
	}
	if rid := strings.TrimSpace(v.Get("request_id")); rid != "" {
		if strings.TrimSpace(v.Get("request_ids")) != "" {
			return q, errors.New("request_id and request_ids cannot be used together")
		}
		q.RequestIDs = []string{rid}
	}
	if raw := strings.TrimSpace(v.Get("decision_ids")); raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 100 {
			return q, errors.New("decision_ids must contain at most 100 values")
		}
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return q, errors.New("decision_ids must not contain empty values")
			}
			if len(part) > 256 {
				return q, errors.New("decision_ids values must be at most 256 bytes")
			}
			q.DecisionIDs = append(q.DecisionIDs, part)
		}
		if len(q.DecisionIDs) == 0 {
			return q, errors.New("decision_ids must contain at least one id")
		}
	}
	if raw := strings.TrimSpace(v.Get("request_ids")); raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 100 {
			return q, errors.New("request_ids must contain at most 100 values")
		}
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return q, errors.New("request_ids must not contain empty values")
			}
			if len(part) > 256 {
				return q, errors.New("request_ids values must be at most 256 bytes")
			}
			q.RequestIDs = append(q.RequestIDs, part)
		}
		if len(q.RequestIDs) == 0 {
			return q, errors.New("request_ids must contain at least one id")
		}
	}

	limit := 0
	if raw := strings.TrimSpace(v.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return q, errors.New("limit must be a non-negative integer")
		}
		limit = n
	}
	q.Limit = limit

	cursor := strings.TrimSpace(v.Get("cursor"))
	if cursor != "" {
		decoded, derr := base64Decode(cursor)
		if derr != nil {
			return q, errors.New("cursor must be a keyset cursor")
		}
		parts := strings.SplitN(strings.TrimSpace(decoded), "|", 2)
		if len(parts) != 2 {
			return q, errors.New("cursor must be a keyset cursor")
		}
		t, terr := time.Parse(time.RFC3339Nano, parts[0])
		if terr != nil {
			t, terr = time.Parse(time.RFC3339, parts[0])
		}
		if terr != nil {
			return q, errors.New("cursor timestamp must be RFC 3339")
		}
		if t.IsZero() {
			return q, errors.New("cursor timestamp must not be zero")
		}
		id, ierr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if ierr != nil || id <= 0 {
			return q, errors.New("cursor id must be a positive integer")
		}
		q.CursorObservedAt = t.UTC()
		q.CursorID = id
		q.HasCursor = true
	}
	return q, nil
}

func base64Decode(s string) (string, error) {
	// Try standard and URL-safe base64 without padding.
	for _, fn := range []func(string) (string, error){
		func(s string) (string, error) {
			b, err := base64.StdEncoding.DecodeString(s)
			return string(b), err
		},
		func(s string) (string, error) {
			b, err := base64.RawStdEncoding.DecodeString(s)
			return string(b), err
		},
		func(s string) (string, error) {
			b, err := base64.URLEncoding.DecodeString(s)
			return string(b), err
		},
		func(s string) (string, error) {
			b, err := base64.RawURLEncoding.DecodeString(s)
			return string(b), err
		},
	} {
		if out, err := fn(s); err == nil {
			return out, nil
		}
	}
	return "", errors.New("not base64")
}
