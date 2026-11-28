package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// Two sources that disagree about one attempt must not leave only one of the
// two reports behind: the stored event keeps the first observation, and the
// disagreement itself is kept so a consumer can see that it happened.
func TestConflictingReportIsKeptAsAConflict(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "minimax", Model: "mm-fast", Source: "agent",
		InputTokens: intPtr(100), InputProvenance: TokenProxyReported,
		OutputTokens: intPtr(20), OutputProvenance: TokenProxyReported,
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	conflict := base
	conflict.OutputTokens = intPtr(25)
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}

	// The stored observation is the first one: a conflict never overwrites it.
	got, err := s.QueryUsageRecords(ctx, UsageQuery{Provider: "minimax"})
	if err != nil {
		t.Fatalf("QueryUsageRecords: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1", len(got))
	}
	if got[0].OutputTokens == nil || *got[0].OutputTokens != 20 {
		t.Fatalf("output_tokens = %v, want the first observation 20", got[0].OutputTokens)
	}

	// The conflict is queryable: both sides of the disagreement, with the
	// channel that produced the count.
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want the one disagreeing field", conflicts)
	}
	c := conflicts[0]
	if c.Field != "output_tokens" {
		t.Fatalf("field = %q, want output_tokens", c.Field)
	}
	if c.OriginalValue != "20" || c.IncomingValue != "25" {
		t.Fatalf("values = %q/%q, want 20/25", c.OriginalValue, c.IncomingValue)
	}
	if c.OriginalProvenance != TokenProxyReported || c.IncomingProvenance != TokenProxyReported {
		t.Fatalf("provenance = %q/%q, want proxy_reported on both sides",
			c.OriginalProvenance, c.IncomingProvenance)
	}
	if c.Attempt != 1 || c.Source != "agent" {
		t.Fatalf("conflict identity = %d/%q, want attempt 1 from agent", c.Attempt, c.Source)
	}
}

// A redelivery of the same event is not a conflict: it changes nothing and
// records no disagreement.
func TestIdenticalRetransmissionRecordsNoConflict(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	rec := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		InputTokens: intPtr(100), InputProvenance: TokenProxyReported,
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	for i := 0; i < 3; i++ {
		if err := s.SaveUsageRecord(ctx, rec); err != nil {
			t.Fatalf("SaveUsageRecord %d: %v", i, err)
		}
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none for an identical redelivery", conflicts)
	}
	events, err := s.QueryUsageRecords(ctx, UsageQuery{Provider: "minimax"})
	if err != nil {
		t.Fatalf("QueryUsageRecords: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
}

// The same conflict reported twice is one conflict: the record of a
// disagreement must not grow with every redelivery of it.
func TestRepeatedConflictIsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	conflict := base
	conflict.Outcome = OutcomeCancelled
	for i := 0; i < 3; i++ {
		if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("SaveUsageRecord conflict %d = %v, want ErrUsageConflict", i, err)
		}
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want one row for one disagreement", conflicts)
	}
	if conflicts[0].Field != "outcome" ||
		conflicts[0].OriginalValue != string(OutcomeSuccess) ||
		conflicts[0].IncomingValue != string(OutcomeCancelled) {
		t.Fatalf("conflict = %+v, want the outcome disagreement", conflicts[0])
	}
}

// A conflict keeps the disagreement about the provenance of a count too: the
// two channels are the fact, not the count.
func TestConflictingProvenanceIsRecorded(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		InputTokens: intPtr(10), InputProvenance: TokenProviderReported,
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	conflict := base
	conflict.InputProvenance = TokenEstimated
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want one row", conflicts)
	}
	if conflicts[0].Field != "input_provenance" ||
		conflicts[0].OriginalValue != string(TokenProviderReported) ||
		conflicts[0].IncomingValue != string(TokenEstimated) {
		t.Fatalf("conflict = %+v, want the provenance disagreement", conflicts[0])
	}
}

// The task class is a bounded vocabulary, and the store enforces it: a direct
// write cannot store a class the routing contract does not know, and the
// schema refuses one too.
func TestTaskClassIsConstrainedInTheStore(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	rec := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		TaskClass: "not-a-class", Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, rec); err == nil {
		t.Fatal("an unknown task class was stored")
	}

	// The schema refuses it as well, so a row that skipped the store's
	// validation cannot hold one either.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_records (request_id, attempt, event_id, schema_version, provider,
		    task_class, source, outcome, observed_at, observed_at_reported, received_at)
		 VALUES ('req-2', 1, 'e2', 1, 'minimax', 'not-a-class', 'agent', 'SUCCESS', ?, 0, ?)`,
		ts(time.Now()), ts(time.Now())); err == nil {
		t.Fatal("the schema accepted an unknown task class")
	}

	// The routing decision carries the same vocabulary.
	decision := RoutingDecisionRecord{
		DecisionID: "dec-1", PolicyVersion: "routing.v1", SessionID: "session-1",
		TaskClass: "not-a-class", Payload: `{}`, CreatedAt: time.Now(),
	}
	if err := s.SaveRoutingDecision(ctx, decision); err == nil {
		t.Fatal("a routing decision with an unknown task class was stored")
	}
	decision.TaskClass = "coding"
	if err := s.SaveRoutingDecision(ctx, decision); err != nil {
		t.Fatalf("SaveRoutingDecision: %v", err)
	}
}

// The conflicts belong to the events: cleanup removes them with the events
// they are about.
func TestConflictsArePrunedWithTheEvents(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	old := time.Now().UTC().Add(-48 * time.Hour)
	rec := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		Outcome: OutcomeSuccess, ObservedAt: old,
	}
	if err := s.SaveUsageRecord(ctx, rec); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	conflict := rec
	conflict.Outcome = OutcomeCancelled
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}
	deleted, err := s.Prune(ctx, Retention{UsageRecords: 24 * time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if deleted["usage_records"] != 1 || deleted["usage_conflicts"] != 1 {
		t.Fatalf("deleted = %v, want the event and its conflict", deleted)
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none after cleanup", conflicts)
	}
}

// A conflict belongs to the event it is about, so it goes when the event goes:
// a conflict that arrives today does not keep an event of last year alive.
func TestConflictDoesNotOutliveItsEvent(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	old := time.Now().UTC().Add(-400 * 24 * time.Hour)
	rec := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		Outcome: OutcomeSuccess, ObservedAt: old,
	}
	if err := s.SaveUsageRecord(ctx, rec); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	// The conflicting report is observed today: it is younger than the event.
	conflict := rec
	conflict.Outcome = OutcomeCancelled
	conflict.ObservedAt = time.Now().UTC()
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}

	deleted, err := s.Prune(ctx, Retention{UsageRecords: 365 * 24 * time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if deleted["usage_records"] != 1 {
		t.Fatalf("deleted = %v, want the expired event", deleted)
	}
	if deleted["usage_conflicts"] != 1 {
		t.Fatalf("deleted = %v, want the conflict of the expired event", deleted)
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none after the event was pruned", conflicts)
	}
}

// One report that disagrees about many fields is kept whole: the bound on the
// conflict history is on reports, not on the fields of a report.
func TestOneReportKeepsEveryDisagreement(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "minimax", Model: "mm-fast",
		TaskClass: "coding", RouteSource: RouteController,
		InputTokens: intPtr(100), InputProvenance: TokenProviderReported,
		OutputTokens: intPtr(20), OutputProvenance: TokenProxyReported,
		Source: "agent", Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	conflict := base
	conflict.Provider = "commandcode"
	conflict.Model = "mm-slow"
	conflict.TaskClass = "reasoning"
	conflict.RouteSource = RouteManual
	conflict.InputTokens = intPtr(101)
	conflict.InputProvenance = TokenEstimated
	conflict.OutputTokens = intPtr(21)
	conflict.Outcome = OutcomePartialStream
	conflict.LatencyMS = int64Ptr(42)
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}

	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	fields := map[string]bool{}
	for _, c := range conflicts {
		fields[c.Field] = true
	}
	want := []string{"provider", "model", "task_class", "route_source", "input_tokens",
		"input_provenance", "output_tokens", "outcome", "latency_ms"}
	for _, field := range want {
		if !fields[field] {
			t.Fatalf("conflicts = %+v, want a row for %q", conflicts, field)
		}
	}
	if len(conflicts) != len(want) {
		t.Fatalf("conflicts = %d, want %d: one row per disagreeing field", len(conflicts), len(want))
	}
}

// The conflict history of an event is bounded, and the bound is said out loud:
// a report that does not fit is reported as dropped, never silently trimmed.
func TestConflictHistoryIsBoundedAndSaysSo(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		InputTokens: intPtr(100), InputProvenance: TokenProviderReported,
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	for i := 0; i < maxConflictReportsPerEvent; i++ {
		conflict := base
		conflict.InputTokens = intPtr(200 + i)
		if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("SaveUsageRecord conflict %d = %v, want ErrUsageConflict", i, err)
		}
	}
	// The next report does not fit, and the caller is told that it was dropped.
	overflow := base
	overflow.InputTokens = intPtr(999)
	err := s.SaveUsageRecord(ctx, overflow)
	if !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord overflow = %v, want ErrUsageConflict", err)
	}
	if !errors.Is(err, ErrUsageConflictTruncated) {
		t.Fatalf("SaveUsageRecord overflow = %v, want the truncation to be said", err)
	}

	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != maxConflictReportsPerEvent {
		t.Fatalf("conflicts = %d, want the %d kept reports", len(conflicts), maxConflictReportsPerEvent)
	}
	for _, c := range conflicts {
		if c.IncomingValue == "999" {
			t.Fatalf("conflicts = %+v, want the dropped report to be absent", conflicts)
		}
	}
}

// The origin of an observation timestamp is part of the event: the same instant
// reported by the source and stamped by this installation are two claims.
func TestTimestampOriginIsPartOfTheEvent(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	// The event was stamped by this installation: the report said nothing
	// about when it was observed.
	base := UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "minimax", Source: "agent",
		Outcome: OutcomeSuccess,
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	stored, err := s.QueryUsageRecords(ctx, UsageQuery{Provider: "minimax"})
	if err != nil {
		t.Fatalf("QueryUsageRecords: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("events = %d, want 1", len(stored))
	}
	if stored[0].ObservedAtReported {
		t.Fatal("the stamped event says the source observed it")
	}

	// The same instant, now claimed as a source observation: the value agrees,
	// the origin does not.
	conflict := base
	conflict.ObservedAt = stored[0].ObservedAt
	conflict.ObservedAtReported = true
	if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("SaveUsageRecord conflict = %v, want ErrUsageConflict", err)
	}

	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want the one disagreeing field", conflicts)
	}
	if conflicts[0].Field != "observed_at_reported" ||
		conflicts[0].OriginalValue != "server_stamped" ||
		conflicts[0].IncomingValue != "reported" {
		t.Fatalf("conflict = %+v, want the timestamp origin disagreement", conflicts[0])
	}
}

// The report id decides both the deduplication and the bound on the history,
// so two different disagreements must never share one. A value may contain any
// character, which is why the parts are length-prefixed instead of joined with
// a delimiter.
func TestConflictReportIDIsUnambiguous(t *testing.T) {
	// Joined with a delimiter, these two would be the same string.
	one := []conflictDiff{{field: "a", originalValue: "b|c", incomingValue: "d"}}
	two := []conflictDiff{{field: "a|b", originalValue: "c", incomingValue: "d"}}
	if conflictReportID(one) == conflictReportID(two) {
		t.Fatal("two different disagreements share a report id")
	}

	// The id does not depend on the order the differences came in.
	forward := []conflictDiff{
		{field: "model", originalValue: "a", incomingValue: "b"},
		{field: "outcome", originalValue: "SUCCESS", incomingValue: "CANCELLED"},
	}
	backward := []conflictDiff{forward[1], forward[0]}
	if conflictReportID(forward) != conflictReportID(backward) {
		t.Fatal("the report id depends on the order of the differences")
	}
}

// Two conflicting reports that disagree about different fields are two reports,
// even when a value contains the character the old encoding joined on.
func TestConflictingReportsAreKeptApart(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Model: "m", Source: "agent",
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}
	for _, model := range []string{"a|b", "a"} {
		conflict := base
		conflict.Model = model
		if err := s.SaveUsageRecord(ctx, conflict); !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("SaveUsageRecord conflict %q = %v, want ErrUsageConflict", model, err)
		}
	}

	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	reports := map[string]bool{}
	for _, c := range conflicts {
		reports[c.ReportID] = true
	}
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want the two conflicting reports kept apart", len(reports))
	}
}

// The bound on the conflict history holds when the conflicting reports arrive
// at the same time: the store serializes the writes, so the count of kept
// reports stays exact and the reports that did not fit are said out loud.
func TestConflictCapHoldsUnderConcurrentSubmissions(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	base := UsageRecord{
		RequestID: "req-1", Provider: "minimax", Source: "agent",
		InputTokens: intPtr(100), InputProvenance: TokenProviderReported,
		Outcome: OutcomeSuccess, ObservedAt: time.Now(),
	}
	if err := s.SaveUsageRecord(ctx, base); err != nil {
		t.Fatalf("SaveUsageRecord: %v", err)
	}

	const reports = 12
	var wg sync.WaitGroup
	errs := make([]error, reports)
	for i := 0; i < reports; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conflict := base
			conflict.InputTokens = intPtr(200 + i)
			errs[i] = s.SaveUsageRecord(ctx, conflict)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("report %d = %v, want ErrUsageConflict", i, err)
		}
	}
	conflicts, err := s.QueryUsageConflicts(ctx, UsageConflictQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("QueryUsageConflicts: %v", err)
	}
	kept := map[string]bool{}
	for _, c := range conflicts {
		kept[c.ReportID] = true
	}
	if len(kept) != maxConflictReportsPerEvent {
		t.Fatalf("reports = %d, want the %d kept reports", len(kept), maxConflictReportsPerEvent)
	}
	truncated := 0
	for _, err := range errs {
		if errors.Is(err, ErrUsageConflictTruncated) {
			truncated++
		}
	}
	if truncated != reports-maxConflictReportsPerEvent {
		t.Fatalf("truncated = %d, want the %d reports that did not fit", truncated, reports-maxConflictReportsPerEvent)
	}
}
