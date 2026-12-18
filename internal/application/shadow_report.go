package application

// The shadow report is the evidence the active-mode decision (#29) is read
// against. It compares what the routing policy would have selected with the
// route that was actually used, and it says plainly when the evidence is too
// thin to act on.
//
// The report is read-only and bounded: it reads a window of persisted shadow
// evaluations plus the request/outcome events of the routes that were actually
// used, and aggregates them into a fixed set of sections. It computes no
// prediction and picks no winner: a suggestion was never called, so nothing
// here says how the suggested route would have performed.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// ShadowReader reads the persisted shadow evaluations of a window.
type ShadowReader interface {
	ShadowDecisions(ctx context.Context, since, until time.Time, limit int) ([]store.ShadowDecisionRecord, error)
}

// UsageReader reads the request/outcome events of the routes that were used.
type UsageReader interface {
	QueryUsageRecords(ctx context.Context, q store.UsageQuery) ([]store.UsageRecord, error)
}

// ShadowWriterStatsProvider reports the state of the shadow writer that
// produced the evaluations.
type ShadowWriterStatsProvider interface {
	ShadowWriterState() ShadowWriterState
}

const (
	// shadowReportDefaultWindow is the observation window a report uses when
	// the caller names none.
	shadowReportDefaultWindow = 24 * time.Hour
	// shadowReportMaxRecords bounds how many evaluations one report reads.
	shadowReportMaxRecords = 1000
	// shadowReportMaxMismatches bounds how many mismatches one report lists.
	// The counts are always complete; only the list is bounded.
	shadowReportMaxMismatches = 50
	// shadowReportUsageBatchSize is how many decision ids one usage query
	// names. The ids are read in batches, so a query stays inside the
	// store's row cap, and an unrelated request cannot crowd out the events
	// of a decision the report is about.
	shadowReportUsageBatchSize = 50
	// shadowReportMaxUsageEvents bounds how many request/outcome events one
	// report reads in total.
	shadowReportMaxUsageEvents = 5000
	// shadowCorrelationGrace is how much later than the window end a usage
	// report may arrive and still be correlated to an evaluation. The report
	// arrives after the request it describes.
	shadowCorrelationGrace = time.Hour
)

// Shadow readiness statuses.
const (
	// ShadowReadinessPASS means every gate is met: the evidence is sufficient
	// for an operator to consider the policy in production traffic. It is
	// evidence, never an authorization.
	ShadowReadinessPASS = "PASS"
	// ShadowReadinessInsufficientData means a gate is not met: the evidence
	// does not yet support a conclusion.
	ShadowReadinessInsufficientData = "INSUFFICIENT_DATA"
	// ShadowReadinessFAIL means the evidence contradicts the policy's own
	// behaviour: the policy did not reproduce the live decision.
	ShadowReadinessFAIL = "FAIL"
)

// Mismatch categories. They say why the suggestion and the route that was used
// differ, in a form a consumer can branch on.
const (
	// MismatchNoCandidate means the policy found no eligible candidate at all.
	MismatchNoCandidate = "no_eligible_candidate"
	// MismatchRouteRejected means the route that was used was eliminated by
	// the policy.
	MismatchRouteRejected = "actual_route_rejected"
	// MismatchOtherCandidate means the policy chose a different eligible
	// candidate.
	MismatchOtherCandidate = "different_candidate"
)

// Reasons why a persisted evaluation cannot be read. They say what an
// operator has to fix to make the evaluation evidence.
const (
	// UnreadableMissingPayload means the record carries no payload at all.
	UnreadableMissingPayload = "missing_payload"
	// UnreadableMalformedPayload means the payload is not valid JSON.
	UnreadableMalformedPayload = "malformed_payload"
	// UnreadableNoIdentity means the payload decodes but names neither a
	// policy version nor a decision id.
	UnreadableNoIdentity = "no_identity"
	// UnreadableNoResult means the payload decodes but holds no outcome of an
	// evaluation.
	UnreadableNoResult = "no_result"
	// UnreadableIdentityMismatch means the payload contradicts the record it
	// is stored with about the selected route.
	UnreadableIdentityMismatch = "identity_mismatch"
)

// ShadowReportRequest asks for a report over an observation window.
type ShadowReportRequest struct {
	// Since and Until bound the observation window, in UTC. A zero Since
	// defaults to one default window before Until, a zero Until to now.
	Since, Until time.Time
	// Limit bounds how many evaluations the report reads.
	Limit int
}

// ShadowReport is the bounded comparison report of the shadow evaluations.
type ShadowReport struct {
	// GeneratedAt is when the report was produced, in UTC.
	GeneratedAt time.Time `json:"generated_at"`
	// Window is the observation window the report covers.
	Window ShadowReportWindow `json:"window"`
	// Policy names the policy and configuration the evidence belongs to.
	Policy ShadowReportPolicy `json:"policy"`
	// Thresholds are the configured evidence thresholds, as they were applied.
	Thresholds ShadowReportThresholds `json:"thresholds"`
	// Totals counts the evaluations.
	Totals ShadowReportTotals `json:"totals"`
	// Recommendations is the distribution of the suggestions.
	Recommendations []ShadowRecommendation `json:"recommendations"`
	// Comparison counts the suggestions against the route actually used.
	Comparison ShadowComparison `json:"comparison"`
	// ActualRoutes summarizes the observed outcomes, grouped by the route that
	// was actually used.
	ActualRoutes []ShadowActualRoute `json:"actual_routes"`
	// Observations describes the quota and health observations the decisions
	// were made from.
	Observations ShadowObservations `json:"observations"`
	// Mismatches lists the disagreements, bounded.
	Mismatches []ShadowMismatch `json:"mismatches"`
	// Writer says what the shadow writer did with the evaluations: how many
	// it wrote, how many failed and how many it dropped. A dropped or failed
	// evaluation is a hole in the evidence. The counters are process-local:
	// they reset on a restart and say nothing about a window that predates
	// the process.
	Writer ShadowWriterState `json:"writer"`
	// Readiness is the summary an operator reads first.
	Readiness ShadowReadiness `json:"readiness"`
}

// ShadowReportWindow is the observation window of a report.
type ShadowReportWindow struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	// DurationSeconds is the length of the requested window in seconds. It is
	// not the length of the evidence: the observations may cover a fraction
	// of it.
	DurationSeconds int64 `json:"duration_seconds"`
	// ObservationStartedAt and ObservationEndedAt bound the evaluations the
	// window actually holds. Evaluations whose request named its route with an
	// explicit override are left out: they are audit records, not evidence.
	ObservationStartedAt *time.Time `json:"observation_started_at,omitempty"`
	ObservationEndedAt   *time.Time `json:"observation_ended_at,omitempty"`
	// ObservationSpanSeconds is how long the evaluations in the window are
	// spread over. The readiness gate measures the evidence on this span,
	// not on the requested window: a day-long window with ten minutes of
	// observations is ten minutes of evidence.
	ObservationSpanSeconds int64 `json:"observation_span_seconds"`
	// EvaluationLimit is how many evaluations the report was allowed to read.
	EvaluationLimit int `json:"evaluation_limit"`
	// EvaluationsRead is how many it actually read. A number below the limit
	// means the window held fewer evaluations than the limit allows.
	EvaluationsRead int `json:"evaluations_read"`
	// EvaluationsTruncated says the window holds more evaluations than the
	// report read: it read the newest ones and left the rest unexamined.
	// The evidence is then a sample of the window, not the window.
	EvaluationsTruncated bool `json:"evaluations_truncated"`
	// UsageEventsRead is how many request/outcome events the report read.
	UsageEventsRead int `json:"usage_events_read"`
	// UsageTruncated says the events read may be incomplete: a query hit its
	// row cap or the report ran out of event budget, so the observed
	// attempts of some decisions may be missing.
	UsageTruncated bool `json:"usage_truncated"`
	// UsageTruncatedDecisions is how many decisions may be missing observed
	// attempts.
	UsageTruncatedDecisions int `json:"usage_truncated_decisions,omitempty"`
}

// ShadowReportPolicy names the policy and configuration behind the evidence.
type ShadowReportPolicy struct {
	// ShadowEnabled says whether shadow evaluation was on for this report.
	ShadowEnabled bool `json:"shadow_enabled"`
	// RoutingMode is the effective routing mode the controller runs in. The
	// shadow evaluation runs in shadow mode only.
	RoutingMode string `json:"routing_mode"`
	// PolicyVersions are the policy versions the evaluations were made under.
	// More than one means the window mixes policy versions.
	PolicyVersions []string `json:"policy_versions"`
	// ConfigFingerprints are the configuration fingerprints the evaluations
	// were made under. More than one means the window mixes configurations.
	ConfigFingerprints []string `json:"config_fingerprints"`
	// CurrentConfigFingerprint is the fingerprint of the configuration the
	// controller runs now. The evidence describes the deployed policy only
	// when it was collected under this configuration.
	CurrentConfigFingerprint string `json:"current_config_fingerprint"`
}

// ShadowReportThresholds are the configured evidence thresholds.
type ShadowReportThresholds struct {
	// MinObservationDurationSeconds is the minimum span the observations must
	// cover before the evidence can be called sufficient.
	MinObservationDurationSeconds int64 `json:"min_observation_duration_seconds"`
	// MinCorrelatedObservations is the minimum number of evaluations that must
	// be correlated to an observed request.
	MinCorrelatedObservations int `json:"min_correlated_observations"`
}

// ShadowReportTotals counts the evaluations of the window.
type ShadowReportTotals struct {
	// Evaluations is every evaluation in the window.
	Evaluations int `json:"evaluations"`
	// Completed is the evaluations that ran against a consistent snapshot.
	Completed int `json:"completed"`
	// Unavailable is the evaluations that could not run: no consistent
	// snapshot was available, so they carry no suggestion.
	Unavailable int `json:"unavailable"`
	// OverrideBacked is the completed evaluations whose request named its own
	// route with an explicit override. Such a request answers no policy
	// question: the route came from the caller, not from the policy. The
	// evaluations are kept — they are the audit record of what the caller
	// asked for — but they are no evidence of the policy's own selection. An
	// evaluation that is also unreadable is counted in this total as well as
	// in Unreadable: the two reasons are independent.
	OverrideBacked int `json:"override_backed"`
	// Unreadable is the completed evaluations whose payload could not be
	// decoded. The report cannot say what they observed, so they are no
	// evidence either, and the report says that they are there. An evaluation
	// that is also override-backed is counted in this total as well as in
	// OverrideBacked.
	Unreadable int `json:"unreadable"`
	// UnreadableReasons counts the unreadable evaluations by the reason they
	// cannot be read: a missing payload, a malformed one, one that names no
	// identity, one that holds no result, and one that contradicts its record.
	// The reasons are a fixed set, so the map is bounded.
	UnreadableReasons map[string]int `json:"unreadable_reasons,omitempty"`
	// PolicyEvidence is the completed evaluations that are evidence of the
	// policy's own selection: the completed ones that were neither override
	// backed nor unreadable. Every count the readiness is read from — the
	// recommendation distribution, the comparison against the route actually
	// used, the correlated observations and the span of the evidence — is
	// computed on these and on nothing else. The number of the excluded
	// completed evaluations is Completed - PolicyEvidence.
	PolicyEvidence int `json:"policy_evidence"`
	// Uncorrelated is the completed evaluations no observed request could be
	// tied to. They are excluded from the matched comparison.
	Uncorrelated int `json:"uncorrelated"`
	// Correlated is the completed evaluations tied to an observed request.
	Correlated int `json:"correlated"`
	// Ambiguous is the correlated evaluations whose observed requests cannot
	// be tied to one route: they used more than one route, or their observed
	// attempts may be missing. They are excluded from the matched comparison
	// and from the actual-route summaries: the route actually used cannot be
	// named.
	Ambiguous int `json:"ambiguous"`
}

// ShadowRecommendation is one bucket of the recommendation distribution.
type ShadowRecommendation struct {
	// Alias is the suggested alias, empty for the no-route bucket.
	Alias string `json:"alias,omitempty"`
	// Provider is the suggested provider, empty for the no-route bucket.
	Provider string `json:"provider,omitempty"`
	// NoRoute marks the bucket of evaluations that found no eligible
	// candidate.
	NoRoute bool `json:"no_route,omitempty"`
	// Count is how many evaluations suggested this route.
	Count int `json:"count"`
	// Share is the fraction of the policy evidence, 0 to 1.
	Share float64 `json:"share"`
}

// ShadowComparison counts the suggestions against the route actually used.
type ShadowComparison struct {
	// Matched is the evaluations whose suggestion was the route that was
	// used.
	Matched int `json:"matched"`
	// Mismatched is the evaluations whose suggestion was not the route that
	// was used.
	Mismatched int `json:"mismatched"`
	// MatchRate is the fraction of the compared evaluations that matched.
	MatchRate float64 `json:"match_rate"`
	// ReasonCounts counts the mismatches by category.
	ReasonCounts map[string]int `json:"reason_counts,omitempty"`
	// Basis says what the comparison is between, so a reader cannot mistake
	// it for a performance comparison.
	Basis string `json:"basis"`
}

// ShadowActualRoute summarizes the observed outcomes of one route that was
// actually used. Nothing here says anything about a route that was suggested
// but not used.
type ShadowActualRoute struct {
	Alias    string `json:"alias"`
	Provider string `json:"provider,omitempty"`
	// Attempts is how many observed attempts used this route.
	Attempts int `json:"attempts"`
	// Outcomes counts the observed outcomes. An unknown or ambiguous outcome
	// is counted as such, never as a success.
	Outcomes map[string]int `json:"outcomes"`
	// ErrorClasses counts the normalized failure reasons.
	ErrorClasses map[string]int `json:"error_classes,omitempty"`
	// RouteSources says where the route came from: the controller's decision
	// or the agent's manual fallback.
	RouteSources map[string]int `json:"route_sources,omitempty"`
	// LatencyMS and TTFTMS summarize the measured times of the attempts. They
	// carry their sample counts: a measurement that was not taken is absent,
	// never zero.
	LatencyMS ShadowMetric `json:"latency_ms"`
	TTFTMS    ShadowMetric `json:"ttft_ms"`
	// Tokens are the token counts of the attempts, with their provenance.
	Tokens ShadowTokenTotals `json:"tokens"`
	// Confidence says how much the sample count supports a conclusion.
	Confidence string `json:"confidence"`
}

// ShadowMetric is a bounded summary of one measured quantity.
type ShadowMetric struct {
	// Samples is how many attempts carried the measurement.
	Samples int `json:"samples"`
	// MeanMS, MinMS and MaxMS are in milliseconds. They are absent when
	// nothing was measured.
	MeanMS int64 `json:"mean_ms,omitempty"`
	MinMS  int64 `json:"min_ms,omitempty"`
	MaxMS  int64 `json:"max_ms,omitempty"`
}

// ShadowTokenTotals sums the token counts of the observed attempts.
type ShadowTokenTotals struct {
	Input  int `json:"input"`
	Output int `json:"output"`
	// InputProvenance and OutputProvenance count the channels the counts came
	// from, so a summed count is never read as a provider-reported one.
	InputProvenance  map[string]int `json:"input_provenance,omitempty"`
	OutputProvenance map[string]int `json:"output_provenance,omitempty"`
}

// ShadowObservations describes the quota and health observations the decisions
// were made from. An unknown observation is counted as unknown, never as zero
// and never as a healthy provider.
type ShadowObservations struct {
	// Evaluations is the completed evaluations the observations come from.
	Evaluations int `json:"evaluations"`
	// CandidateObservations is how many candidate observations were read.
	CandidateObservations int `json:"candidate_observations"`
	// QuotaKnown and QuotaUnknown count the candidate quota observations.
	QuotaKnown   int `json:"quota_known"`
	QuotaUnknown int `json:"quota_unknown"`
	// QuotaUnknownReasons counts the reasons an unknown quota observation had.
	QuotaUnknownReasons map[string]int `json:"quota_unknown_reasons,omitempty"`
	// StaleQuota counts the candidate quota observations that were stale.
	StaleQuota int `json:"stale_quota"`
	// HealthKnown and HealthUnknown count the candidate health observations.
	HealthKnown   int `json:"health_known"`
	HealthUnknown int `json:"health_unknown"`
	// HealthUnknownReasons counts the reasons an unknown health observation
	// had.
	HealthUnknownReasons map[string]int `json:"health_unknown_reasons,omitempty"`
	// OldestQuotaObservedAt and NewestQuotaObservedAt bound the quota
	// observations, and the health ones likewise. They label the timing
	// difference between the decision-time snapshot and this report.
	OldestQuotaObservedAt  *time.Time `json:"oldest_quota_observed_at,omitempty"`
	NewestQuotaObservedAt  *time.Time `json:"newest_quota_observed_at,omitempty"`
	OldestHealthObservedAt *time.Time `json:"oldest_health_observed_at,omitempty"`
	NewestHealthObservedAt *time.Time `json:"newest_health_observed_at,omitempty"`
	// MaxSnapshotAgeSeconds is how old the oldest observation in a snapshot
	// was when the decision was made.
	MaxSnapshotAgeSeconds int64 `json:"max_snapshot_age_seconds"`
}

// ShadowMismatch is one disagreement between the suggestion and the route that
// was used.
type ShadowMismatch struct {
	// At is when the evaluation was recorded, in UTC.
	At time.Time `json:"at"`
	// ShadowID identifies the evaluation.
	ShadowID string `json:"shadow_id"`
	// DecisionID is the live decision the evaluation belongs to.
	DecisionID string `json:"decision_id,omitempty"`
	// SuggestedAlias and SuggestedProvider are what the policy would have
	// selected. They are empty when the policy found no candidate.
	SuggestedAlias    string `json:"suggested_alias,omitempty"`
	SuggestedProvider string `json:"suggested_provider,omitempty"`
	// ActualAlias and ActualProvider are the route that was used.
	ActualAlias    string `json:"actual_alias"`
	ActualProvider string `json:"actual_provider,omitempty"`
	// ReasonCode is the policy's reason code behind the suggestion.
	ReasonCode string `json:"reason_code,omitempty"`
	// Category is the machine-readable kind of disagreement.
	Category string `json:"category"`
	// Detail explains the disagreement in one line.
	Detail string `json:"detail"`
}

// ShadowReadiness is the readiness summary of the evidence.
type ShadowReadiness struct {
	// Status is PASS, INSUFFICIENT_DATA or FAIL.
	Status string `json:"status"`
	// Summary is one sentence saying what the status rests on.
	Summary string `json:"summary"`
	// Gates are the exact checks the status rests on.
	Gates []ShadowGate `json:"gates"`
	// Reasons list what keeps the evidence from being sufficient.
	Reasons []string `json:"reasons,omitempty"`
}

// ShadowGate is one readiness check.
type ShadowGate struct {
	// Name identifies the gate.
	Name string `json:"name"`
	// Required is what the gate demands.
	Required string `json:"required"`
	// Observed is what the evidence shows.
	Observed string `json:"observed"`
	// Met says whether the demand is satisfied.
	Met bool `json:"met"`
	// Detail explains the gate in one line.
	Detail string `json:"detail,omitempty"`
}

// ShadowReportService builds the shadow comparison report.
type ShadowReportService struct {
	cfg    config.Config
	shadow ShadowReader
	usage  UsageReader
	writer ShadowWriterStatsProvider
	// currentFingerprint identifies the configuration the controller runs now.
	// The evidence describes the deployed policy only when it was collected
	// under this configuration.
	currentFingerprint string
}

// NewShadowReportService creates the report service. It reads the persisted
// evaluations and the observed events; it never writes.
func NewShadowReportService(cfg config.Config, shadow ShadowReader, usage UsageReader) *ShadowReportService {
	return &ShadowReportService{
		cfg:                cfg,
		shadow:             shadow,
		usage:              usage,
		currentFingerprint: routing.ConfigFingerprint(cfg.RuntimeCatalogue()),
	}
}

// mode is the effective routing mode of the deployment the report describes.
// An unset mode is manual: without a mode the shadow evaluation does not run.
func (s *ShadowReportService) mode() settings.RoutingMode {
	return s.cfg.Routing.Mode.OrDefault()
}

// WithWriterStats attaches the shadow writer whose state the report shows. The
// writer is optional: a report without it says nothing about dropped or failed
// evaluations, and cannot certify that the evidence of its window is complete.
func (s *ShadowReportService) WithWriterStats(w ShadowWriterStatsProvider) *ShadowReportService {
	s.writer = w
	return s
}

// Report builds the bounded comparison report for the requested window.
//
// The report is never an error for missing data: an empty window, an
// uncorrelated evaluation or an unknown observation is reported as such, not
// turned into a zero, a success or a winner.
func (s *ShadowReportService) Report(ctx context.Context, req ShadowReportRequest) (ShadowReport, error) {
	now := time.Now().UTC()
	until := req.Until
	if until.IsZero() {
		until = now
	}
	since := req.Since
	if since.IsZero() {
		since = until.Add(-shadowReportDefaultWindow)
	}
	limit := req.Limit
	if limit <= 0 || limit > shadowReportMaxRecords {
		limit = shadowReportMaxRecords
	}
	report := ShadowReport{
		GeneratedAt: now,
		Window: ShadowReportWindow{
			Since:           since.UTC(),
			Until:           until.UTC(),
			DurationSeconds: int64(until.Sub(since).Seconds()),
			EvaluationLimit: limit,
		},
		Policy: ShadowReportPolicy{
			ShadowEnabled: s.mode() == settings.RoutingModeShadow,
			RoutingMode:   string(s.mode()),
		},
		Thresholds: ShadowReportThresholds{
			MinObservationDurationSeconds: int64(s.cfg.Shadow.MinObservationDuration.Seconds()),
			MinCorrelatedObservations:     s.cfg.Shadow.MinCorrelatedObservations,
		},
	}
	// The writer state is taken before the evaluations are read, and the
	// window was closed before that: the upper bound of the window is fixed
	// first, and the writer stamps every evaluation when it accepts it. An
	// evaluation accepted after this point therefore carries a later
	// timestamp and lies outside the window, while an evaluation that
	// belongs to the window is either in the store or still outstanding, and
	// the outstanding ones are named in the state.
	if s.writer != nil {
		report.Writer = s.writer.ShadowWriterState()
	}
	if s.shadow == nil {
		report.Readiness = insufficient("shadow evaluation is not available in this deployment")
		return report, nil
	}
	// The report reads one evaluation more than it analyses: a window that
	// holds more evaluations than the limit is then visible instead of being
	// silently cut down to the newest ones.
	records, err := s.shadow.ShadowDecisions(ctx, since, until, limit+1)
	if err != nil {
		return report, err
	}
	if len(records) > limit {
		report.Window.EvaluationsTruncated = true
		records = records[:limit]
	}
	report.Window.EvaluationsRead = len(records)

	// The usage events are read over a slightly wider window than the
	// evaluations: a usage report arrives after the request it describes, so
	// an evaluation at the end of the window is correlated by an event that
	// lands after it.
	usage, err := s.readUsage(ctx, records, since, until.Add(shadowCorrelationGrace))
	if err != nil {
		return report, err
	}
	report.Window.UsageEventsRead = len(usage.events)
	report.Window.UsageTruncated = usage.cut
	report.Window.UsageTruncatedDecisions = len(usage.decisions)

	agg := newShadowAggregation(report.Thresholds, s.currentFingerprint)
	agg.add(records, usage.events, usage.decisions)
	agg.fill(&report)
	if s.mode() != settings.RoutingModeShadow && report.Totals.Evaluations == 0 {
		report.Readiness = insufficient("shadow evaluation is not running: the routing mode is not shadow")
	}
	return report, nil
}

// usageRead is what one report read of the observed events: the events
// themselves, the decisions whose events may be incomplete, and whether the
// read was cut short.
type usageRead struct {
	events []store.UsageRecord
	// decisions names the decisions whose observed attempts may be missing: a
	// query hit its row cap, or the report ran out of event budget before it
	// queried them, so the route they used cannot be named.
	decisions map[string]bool
	// cut says the read was cut short and the evidence is incomplete.
	cut bool
}

// readUsage reads the observed events of the decisions the evaluations name.
//
// The events are read by decision id, not by a flat scan of the window: an
// unrelated request must not crowd out the events of a decision the report is
// about. The ids are read in bounded batches, so a query stays inside the
// store's row cap, and the report says so when a batch hit that cap.
func (s *ShadowReportService) readUsage(ctx context.Context, records []store.ShadowDecisionRecord, since, until time.Time) (usageRead, error) {
	out := usageRead{decisions: map[string]bool{}}
	if s.usage == nil {
		return out, nil
	}
	ids := decisionIDs(records)
	for start := 0; start < len(ids); start += shadowReportUsageBatchSize {
		end := min(start+shadowReportUsageBatchSize, len(ids))
		batch, err := s.usage.QueryUsageRecords(ctx, store.UsageQuery{
			Since:       since,
			Until:       until,
			DecisionIDs: ids[start:end],
			Limit:       store.MaxUsageQueryLimit,
		})
		if err != nil {
			return out, err
		}
		if len(batch) >= store.MaxUsageQueryLimit {
			// The query may have held more events than it returned: the
			// attempts of these decisions may be missing, so the route they
			// used cannot be named.
			for _, id := range ids[start:end] {
				out.decisions[id] = true
			}
			out.cut = true
		}
		out.events = append(out.events, batch...)
		if len(out.events) >= shadowReportMaxUsageEvents {
			// The read ran out of event budget. The decisions that were
			// never queried are not known to be uncorrelated: their attempts
			// were never read, so they are incomplete, and incomplete means
			// ambiguous.
			out.cut = true
			for _, id := range ids[end:] {
				out.decisions[id] = true
			}
			break
		}
	}
	return out, nil
}

// decisionIDs are the live decisions the evaluations name, without repeats.
func decisionIDs(records []store.ShadowDecisionRecord) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(records))
	for _, rec := range records {
		if rec.DecisionID == "" || seen[rec.DecisionID] {
			continue
		}
		seen[rec.DecisionID] = true
		out = append(out, rec.DecisionID)
	}
	return out
}

// shadowRoute is the identity of a route: an alias and the provider behind
// it. The same alias served by two providers is two routes, and the report
// never merges them.
type shadowRoute struct {
	Alias    string
	Provider string
}

// shadowAggregation accumulates the evidence of one report.
type shadowAggregation struct {
	thresholds ShadowReportThresholds
	// currentFingerprint is the fingerprint of the configuration the
	// controller runs now.
	currentFingerprint string

	totals    ShadowReportTotals
	recommend map[string]*ShadowRecommendation
	compare   ShadowComparison
	obs       ShadowObservations
	routes    map[shadowRoute]*ShadowActualRoute
	mismatch  []ShadowMismatch

	policyVersions []string
	fingerprints   []string

	// observationStart and observationEnd bound the evaluations the window
	// holds. The span between them is how long the evidence covers.
	observationStart *time.Time
	observationEnd   *time.Time

	// policyViolations counts the evaluations whose suggestion did not
	// reproduce the live decision.
	policyViolations int
}

// newShadowAggregation starts an empty aggregation.
func newShadowAggregation(thresholds ShadowReportThresholds, currentFingerprint string) *shadowAggregation {
	return &shadowAggregation{
		thresholds:         thresholds,
		currentFingerprint: currentFingerprint,
		recommend:          map[string]*ShadowRecommendation{},
		compare: ShadowComparison{
			ReasonCounts: map[string]int{},
			Basis: "the policy's suggestion against the alias and provider the request actually used; " +
				"the suggested route was never called, so no outcome is attributed to it",
		},
		obs: ShadowObservations{
			QuotaUnknownReasons:  map[string]int{},
			HealthUnknownReasons: map[string]int{},
		},
		routes: map[shadowRoute]*ShadowActualRoute{},
	}
}

// add folds the evaluations and the observed events into the aggregation.
//
// incomplete names the decisions whose observed attempts may be missing: the
// route they used cannot be named, so they are compared with nothing.
func (a *shadowAggregation) add(records []store.ShadowDecisionRecord, events []store.UsageRecord, incomplete map[string]bool) {
	eventsByDecision := map[string][]store.UsageRecord{}
	for _, ev := range events {
		if ev.DecisionID == "" {
			continue
		}
		eventsByDecision[ev.DecisionID] = append(eventsByDecision[ev.DecisionID], ev)
	}
	correlatedDecisions := map[string]bool{}

	for _, rec := range records {
		a.totals.Evaluations++
		a.policyVersions = appendUnique(a.policyVersions, rec.PolicyVersion)
		a.fingerprints = appendUnique(a.fingerprints, rec.ConfigFingerprint)
		decision, unreadableReason := shadowPayloadReason(rec)
		payloadOK := unreadableReason == ""
		override := overrideBacked(rec, decision, payloadOK)
		if rec.Status != store.ShadowStatusOK {
			// An evaluation that could not run against a consistent snapshot
			// is a failed evaluation. It suggests nothing and is compared
			// with nothing.
			a.totals.Unavailable++
			continue
		}
		a.totals.Completed++
		if !payloadOK {
			// The evaluation cannot be read: the report does not know what it
			// observed, so it says nothing about the policy. It is no
			// evidence, and the report says that it is there. Whether the
			// request named its route is a separate question, and it does not
			// make the record readable: an override-backed evaluation whose
			// payload is damaged is both override-backed and unreadable.
			a.totals.Unreadable++
			if a.totals.UnreadableReasons == nil {
				a.totals.UnreadableReasons = map[string]int{}
			}
			a.totals.UnreadableReasons[unreadableReason]++
		}
		if override {
			// The request named its own route, so the route was not the
			// policy's choice. The evaluation is kept as the audit record of
			// what the caller asked for, and it is excluded from every count
			// the readiness is read from.
			a.totals.OverrideBacked++
			continue
		}
		if !payloadOK {
			continue
		}
		// The span of the evidence is the span of the evaluations that count
		// as evidence: an evaluation of a request that named its route says
		// nothing about the policy, a failed evaluation observed nothing, and
		// an evaluation that cannot be read cannot be judged. None of them
		// stretches the window the evidence covers, so the duration gate
		// cannot be met by evaluations that carry no evidence.
		a.observationStart = earlier(a.observationStart, rec.CreatedAt)
		a.observationEnd = later(a.observationEnd, rec.CreatedAt)
		a.totals.PolicyEvidence++
		a.addRecommendation(rec)
		a.addObservations(rec, decision)
		suggested := shadowRoute{Alias: rec.SuggestedAlias, Provider: rec.SuggestedProvider}
		live := shadowRoute{Alias: rec.LiveAlias, Provider: rec.LiveProvider}
		if suggested != live {
			a.policyViolations++
		}

		usage := eventsByDecision[rec.DecisionID]
		if incomplete[rec.DecisionID] {
			// The observed attempts of this decision may be missing, so the
			// route actually used cannot be named. The report did not
			// establish that the request was uncorrelated: it stopped reading,
			// so the decision is ambiguous, not uncorrelated.
			a.totals.Ambiguous++
			continue
		}
		if len(usage) == 0 {
			// No observed request could be tied to this evaluation: it is
			// excluded from the matched comparison rather than counted as a
			// match.
			a.totals.Uncorrelated++
			continue
		}
		actual, ok := actualRoute(usage)
		if !ok {
			// The observed requests used more than one route: the route
			// actually used cannot be named, so the evaluation is ambiguous
			// and compared with nothing.
			a.totals.Ambiguous++
			continue
		}
		a.totals.Correlated++
		// Only an unambiguous evaluation contributes its observed attempts
		// to the outcome summaries: the outcomes belong to the route that
		// was actually used, and that route is named here.
		correlatedDecisions[rec.DecisionID] = true
		if actual.Alias == suggested.Alias && actual.Provider == suggested.Provider {
			a.compare.Matched++
		} else {
			a.compare.Mismatched++
			a.compare.ReasonCounts[mismatchCategory(rec, actual)]++
			if len(a.mismatch) < shadowReportMaxMismatches {
				a.mismatch = append(a.mismatch, shadowMismatch(rec, actual))
			}
		}
	}

	// The observed outcomes are summarized for the routes that were actually
	// used, and only for the requests the evaluations could be tied to.
	for _, ev := range events {
		if ev.DecisionID == "" || !correlatedDecisions[ev.DecisionID] {
			continue
		}
		a.addEvent(ev)
	}
	if a.compare.Matched+a.compare.Mismatched > 0 {
		a.compare.MatchRate = float64(a.compare.Matched) / float64(a.compare.Matched+a.compare.Mismatched)
	}
}

// excluded is the number of the completed evaluations that are no policy
// evidence: the ones whose request named its route, the ones that cannot be
// read, and the ones that are both. The two reasons overlap, so the excluded
// number is not the sum of the two totals.
func (a *shadowAggregation) excluded() int {
	return a.totals.Completed - a.totals.PolicyEvidence
}

// overrideBacked says whether the evaluation belongs to a request that named
// its route with an explicit override.
//
// Such a request answers no policy question: the route came from the caller,
// not from the policy, so the evaluation cannot show that the policy would
// have selected the same route. The record is kept — it is the audit trail of
// what the caller asked for — but it is no evidence of the policy's own
// selection.
//
// The decision is read from the persisted payload, so the classification
// survives the record: it does not depend on the report being able to see the
// live request. When the payload cannot be read, the reason code still names
// an override when the override chose the route.
//
// The record's own marker is authoritative: it says that the request carried
// an override even when the payload is damaged, so a rejected override can
// never be counted as evidence about the policy.
//
// The sources are combined, not ranked: a record that says in any of them that
// the request named its route is excluded from the evidence. The exclusion is
// the safe direction — a record that contradicts itself about the override is
// not evidence either way, and counting it would be the unsafe choice.
func overrideBacked(rec store.ShadowDecisionRecord, decision routing.Decision, ok bool) bool {
	if rec.OverrideRequested {
		return true
	}
	if ok && (decision.OverrideRequested || decision.Request.Override != nil) {
		return true
	}
	return rec.ReasonCode == string(routing.ReasonSelectedByOverride)
}

// addRecommendation counts one suggestion in the distribution.
func (a *shadowAggregation) addRecommendation(rec store.ShadowDecisionRecord) {
	key := rec.SuggestedAlias + "\x00" + rec.SuggestedProvider
	bucket, ok := a.recommend[key]
	if !ok {
		bucket = &ShadowRecommendation{Alias: rec.SuggestedAlias, Provider: rec.SuggestedProvider}
		if rec.SuggestedAlias == "" {
			bucket.NoRoute = true
		}
		a.recommend[key] = bucket
	}
	bucket.Count++
}

// addObservations counts the quota and health observations one evaluation was
// made from.
func (a *shadowAggregation) addObservations(rec store.ShadowDecisionRecord, decision routing.Decision) {
	a.obs.Evaluations++
	for _, c := range decision.Candidates {
		a.obs.CandidateObservations++
		switch {
		case c.QuotaState == "":
			a.obs.QuotaUnknown++
			a.obs.QuotaUnknownReasons["not_observed"]++
		case c.QuotaState == string(quota.QuotaUnknown):
			a.obs.QuotaUnknown++
			reason := c.QuotaUnknownReason
			if reason == "" {
				reason = "unknown"
			}
			a.obs.QuotaUnknownReasons[reason]++
			if reason == string(quota.StaleObservation) {
				a.obs.StaleQuota++
			}
		default:
			a.obs.QuotaKnown++
		}
		if c.HealthState == "" {
			a.obs.HealthUnknown++
			a.obs.HealthUnknownReasons["not_observed"]++
		} else if c.HealthState == string(quota.HealthUnknown) {
			a.obs.HealthUnknown++
			reason := c.HealthReason
			if reason == "" {
				reason = "unknown"
			}
			a.obs.HealthUnknownReasons[reason]++
		} else {
			a.obs.HealthKnown++
		}
		if c.QuotaObservedAt != nil {
			a.obs.OldestQuotaObservedAt = earlier(a.obs.OldestQuotaObservedAt, *c.QuotaObservedAt)
			a.obs.NewestQuotaObservedAt = later(a.obs.NewestQuotaObservedAt, *c.QuotaObservedAt)
			if rec.SnapshotAt != nil {
				if age := rec.SnapshotAt.Sub(*c.QuotaObservedAt).Seconds(); age > float64(a.obs.MaxSnapshotAgeSeconds) {
					a.obs.MaxSnapshotAgeSeconds = int64(age)
				}
			}
		}
		if c.HealthObservedAt != nil {
			a.obs.OldestHealthObservedAt = earlier(a.obs.OldestHealthObservedAt, *c.HealthObservedAt)
			a.obs.NewestHealthObservedAt = later(a.obs.NewestHealthObservedAt, *c.HealthObservedAt)
		}
	}
}

// addEvent folds one observed attempt into the summary of its route.
func (a *shadowAggregation) addEvent(ev store.UsageRecord) {
	// The route is an alias and the provider behind it: two providers serving
	// the same alias are two routes and are never merged.
	key := shadowRoute{Alias: ev.Model, Provider: ev.Provider}
	route, ok := a.routes[key]
	if !ok {
		route = &ShadowActualRoute{
			Alias:    ev.Model,
			Provider: ev.Provider,
			Outcomes: map[string]int{},
		}
		a.routes[key] = route
	}
	route.Attempts++
	route.Outcomes[string(ev.Outcome)]++
	if ev.ErrorClass != "" {
		if route.ErrorClasses == nil {
			route.ErrorClasses = map[string]int{}
		}
		route.ErrorClasses[string(ev.ErrorClass)]++
	}
	if ev.RouteSource != "" {
		if route.RouteSources == nil {
			route.RouteSources = map[string]int{}
		}
		route.RouteSources[string(ev.RouteSource)]++
	}
	if ev.LatencyMS != nil {
		addMetric(&route.LatencyMS, *ev.LatencyMS)
	}
	if ev.TTFTMS != nil {
		addMetric(&route.TTFTMS, *ev.TTFTMS)
	}
	if ev.InputTokens != nil {
		route.Tokens.Input += *ev.InputTokens
		addProvenance(&route.Tokens.InputProvenance, string(ev.InputProvenance))
	}
	if ev.OutputTokens != nil {
		route.Tokens.Output += *ev.OutputTokens
		addProvenance(&route.Tokens.OutputProvenance, string(ev.OutputProvenance))
	}
}

// fill writes the aggregation into the report.
func (a *shadowAggregation) fill(report *ShadowReport) {
	report.Totals = a.totals
	report.Policy.PolicyVersions = a.policyVersions
	report.Policy.ConfigFingerprints = a.fingerprints
	report.Policy.CurrentConfigFingerprint = a.currentFingerprint
	report.Window.ObservationStartedAt = a.observationStart
	report.Window.ObservationEndedAt = a.observationEnd
	if a.observationStart != nil && a.observationEnd != nil {
		report.Window.ObservationSpanSeconds = int64(a.observationEnd.Sub(*a.observationStart).Seconds())
	}
	report.Comparison.Matched = a.compare.Matched
	report.Comparison.Mismatched = a.compare.Mismatched
	report.Comparison.MatchRate = a.compare.MatchRate
	report.Comparison.Basis = a.compare.Basis
	if len(a.compare.ReasonCounts) > 0 {
		report.Comparison.ReasonCounts = a.compare.ReasonCounts
	}
	report.Observations = a.obs
	report.Mismatches = a.mismatch

	recommendations := make([]ShadowRecommendation, 0, len(a.recommend))
	for _, bucket := range a.recommend {
		if a.totals.PolicyEvidence > 0 {
			bucket.Share = float64(bucket.Count) / float64(a.totals.PolicyEvidence)
		}
		recommendations = append(recommendations, *bucket)
	}
	sort.Slice(recommendations, func(i, j int) bool {
		if recommendations[i].Count != recommendations[j].Count {
			return recommendations[i].Count > recommendations[j].Count
		}
		return recommendations[i].Alias < recommendations[j].Alias
	})
	report.Recommendations = recommendations

	routes := make([]ShadowActualRoute, 0, len(a.routes))
	for _, route := range a.routes {
		route.Confidence = confidence(route.Attempts, a.thresholds.MinCorrelatedObservations)
		routes = append(routes, *route)
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Attempts != routes[j].Attempts {
			return routes[i].Attempts > routes[j].Attempts
		}
		if routes[i].Alias != routes[j].Alias {
			return routes[i].Alias < routes[j].Alias
		}
		return routes[i].Provider < routes[j].Provider
	})
	report.ActualRoutes = routes

	report.Readiness = a.readiness(report)
}

// readiness applies the gates. A gate that is not met holds the status at
// INSUFFICIENT_DATA; a policy that does not reproduce its own live decisions
// fails.
func (a *shadowAggregation) readiness(report *ShadowReport) ShadowReadiness {
	covered, coverage := writerCoverage(report)
	gates := []ShadowGate{
		{
			Name:     "policy_evidence",
			Required: "the evidence comes from requests the policy routed on its own: a request that named its route answers no policy question",
			Observed: fmt.Sprintf("%d evaluations are evidence of the policy's own selection, %d were excluded",
				a.totals.PolicyEvidence, a.excluded()),
			Met:    a.totals.PolicyEvidence > 0,
			Detail: "an evaluation of a request that carried an explicit override says what the caller asked for, not what the policy would have chosen, and an evaluation that cannot be read says nothing at all: both are kept as audit records and excluded from the evidence",
		},
		{
			Name:     "observation_duration",
			Required: fmt.Sprintf("the evaluations span at least %d seconds", a.thresholds.MinObservationDurationSeconds),
			Observed: fmt.Sprintf("%d seconds of evaluations across %d evaluations", report.Window.ObservationSpanSeconds, a.totals.PolicyEvidence),
			Met:      report.Window.ObservationSpanSeconds >= a.thresholds.MinObservationDurationSeconds,
			Detail:   "the configured minimum observation duration, measured on the evaluations the window holds and not on the requested window",
		},
		{
			Name:     "correlated_observations",
			Required: fmt.Sprintf("at least %d evaluations are correlated to an observed request", a.thresholds.MinCorrelatedObservations),
			Observed: fmt.Sprintf("%d correlated, %d uncorrelated, %d ambiguous, %d excluded",
				a.totals.Correlated, a.totals.Uncorrelated, a.totals.Ambiguous, a.excluded()),
			Met:    a.totals.Correlated >= a.thresholds.MinCorrelatedObservations,
			Detail: "the configured minimum number of correlated observations",
		},
		{
			Name:     "config_consistency",
			Required: "every evaluation in the window was made under one configuration, and that configuration is the one the controller runs now",
			Observed: fmt.Sprintf("%d configuration fingerprints in the window, the running configuration is %s",
				len(a.fingerprints), a.currentFingerprint),
			Met:    a.configConsistent(),
			Detail: "the evidence must describe the configuration that is deployed: a window that mixes configurations, or one collected under a configuration that has changed since, describes a policy that is no longer the one running",
		},
		{
			Name:     "evaluation_failures",
			Required: "no evaluation failed for want of a consistent snapshot",
			Observed: fmt.Sprintf("%d unavailable", a.totals.Unavailable),
			Met:      a.totals.Unavailable == 0,
			Detail:   "an evaluation without a consistent snapshot suggests nothing and proves nothing",
		},
		{
			Name:     "evidence_completeness",
			Required: "no evaluation was dropped or failed since the writer started, no evaluation of the window is still waiting to be written, no observed event was truncated, no evaluation was left unread, and the writer covered the whole window",
			Observed: fmt.Sprintf("%d evaluations dropped and %d evaluations failed since the writer started, %s, %d observed event reads truncated, %d evaluations could not be read%s%s%s",
				report.Writer.Dropped, report.Writer.Failed, outstandingNote(report), report.Window.UsageTruncatedDecisions,
				a.totals.Unreadable, unreadableReasonNote(a.totals.UnreadableReasons), evaluationTruncationNote(report.Window), coverage),
			Met: report.Writer.Dropped == 0 && report.Writer.Failed == 0 && !report.outstandingInWindow() &&
				a.totals.Unreadable == 0 &&
				!report.Window.UsageTruncated && !report.Window.EvaluationsTruncated && covered,
			Detail: "a hole in the evidence is a hole in the conclusion, and an evaluation that is still on its way to the store is not in the evidence yet: an evaluation that belongs to the window keeps the window from being certified, and one that was accepted after the window closed belongs to a later window. The dropped and the failed evaluations are counted since the writer started and not only inside the window: the writer does not remember when they happened, so one drop in the life of the process keeps the gate from being met until the process restarts",
		},
		{
			Name:     "policy_reproduction",
			Required: "every evaluation of policy evidence suggests the same route (alias and provider) its live decision returned",
			Observed: fmt.Sprintf("%d deviations", a.policyViolations),
			Met:      a.policyViolations == 0,
			Detail:   "the shadow branch re-evaluates the same policy, so this gate is a self-consistency check: the branch must reproduce the live decision",
		},
	}
	var reasons []string
	for _, g := range gates {
		if !g.Met {
			reasons = append(reasons, g.Name+": "+g.Required+", observed "+g.Observed)
		}
	}
	status := ShadowReadinessPASS
	summary := "every gate is met: the evidence is sufficient for an operator to review the policy in production traffic"
	failed := false
	for _, g := range gates {
		if g.Met {
			continue
		}
		if g.Name == "policy_reproduction" {
			failed = true
			continue
		}
		status = ShadowReadinessInsufficientData
	}
	if failed {
		status = ShadowReadinessFAIL
		summary = "the shadow evaluations did not reproduce the live decisions: the evidence does not describe the deployed policy"
	} else if status == ShadowReadinessInsufficientData {
		summary = "the evidence is too thin to act on: one or more gates are not met"
	}
	return ShadowReadiness{Status: status, Summary: summary, Gates: gates, Reasons: reasons}
}

// configConsistent says whether the evidence was collected under one
// configuration, and under the configuration the controller runs now.
//
// Evidence collected under a configuration that has changed since describes a
// policy that is no longer deployed, so it cannot be read as evidence about
// the policy that runs. A window that mixes configurations cannot be read as
// evidence about any of them: the comparison would blend two policies.
//
// A window that holds no evaluation has nothing to be inconsistent with.
func (a *shadowAggregation) configConsistent() bool {
	if len(a.fingerprints) == 0 {
		return true
	}
	return len(a.fingerprints) == 1 && a.fingerprints[0] == a.currentFingerprint
}

// unreadableReasonNote names the reasons the unreadable evaluations could not
// be read, so a reader of the report knows what to fix.
func unreadableReasonNote(reasons map[string]int) string {
	if len(reasons) == 0 {
		return ""
	}
	names := make([]string, 0, len(reasons))
	for _, reason := range []string{
		UnreadableMissingPayload,
		UnreadableMalformedPayload,
		UnreadableNoIdentity,
		UnreadableNoResult,
		UnreadableIdentityMismatch,
	} {
		if count, ok := reasons[reason]; ok {
			names = append(names, fmt.Sprintf("%d %s", count, reason))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return " (" + strings.Join(names, ", ") + ")"
}

// evaluationTruncationNote says that the window holds evaluations the report
// did not read.
func evaluationTruncationNote(window ShadowReportWindow) string {
	if !window.EvaluationsTruncated {
		return ""
	}
	return fmt.Sprintf(", the window holds more evaluations than the %d the report read", window.EvaluationLimit)
}

// outstandingInWindow says whether an evaluation that is still waiting to be
// written belongs to the window.
//
// The writer stamps an evaluation when it accepts it, and the report closes
// its window before it reads anything, so the outstanding evaluations tell
// whether the window is missing evidence. An evaluation that was accepted
// after the window closed belongs to a later window, and one that was
// accepted before the window opened belongs to an earlier one: neither says
// anything about this window.
//
// The oldest and the newest outstanding evaluations bound the rest: when they
// lie on one side of the window, every outstanding evaluation lies there too.
// When they straddle the window, one of them may belong to it, and the report
// says so.
func (r *ShadowReport) outstandingInWindow() bool {
	if r.Writer.Pending == 0 {
		return false
	}
	oldest := r.Writer.OldestPendingAt
	if oldest.IsZero() {
		// The writer says that something is outstanding but not when it was
		// accepted: the report cannot tell whether it belongs to the window,
		// so it takes the safe side and says that it does.
		return true
	}
	if oldest.After(r.Window.Until) {
		// Everything outstanding was accepted after the window closed.
		return false
	}
	newest := r.Writer.NewestPendingAt
	if !newest.IsZero() && newest.Before(r.Window.Since) {
		// Everything outstanding was accepted before the window opened.
		return false
	}
	return true
}

// outstandingNote says what is still on its way to the store, and whether it
// belongs to the window the report certifies.
func outstandingNote(r *ShadowReport) string {
	if r.Writer.Pending == 0 {
		return "no evaluation is waiting to be written"
	}
	if r.outstandingInWindow() {
		return fmt.Sprintf("%d evaluations are still waiting to be written, and one of them belongs to the window", r.Writer.Pending)
	}
	if !r.Writer.NewestPendingAt.IsZero() && r.Writer.NewestPendingAt.Before(r.Window.Since) {
		return fmt.Sprintf("%d evaluations are still waiting to be written, and all of them were accepted before the window opened", r.Writer.Pending)
	}
	return fmt.Sprintf("%d evaluations are still waiting to be written, and all of them were accepted after the window closed", r.Writer.Pending)
}

// writerCoverage says whether the writer observed the whole requested window,
// and why not when it did not.
//
// The writer counters are process-local: they cover the evaluations this
// process wrote and nothing before it. A window that opens before the writer
// started holds evaluations this process never saw, and their counters cannot
// speak about them — so the evidence of such a window is not certified
// complete. A window that ends after the report was produced asks about
// evaluations that have not happened yet, and the counters cannot speak about
// them either.
func writerCoverage(report *ShadowReport) (bool, string) {
	writer := report.Writer
	switch {
	case writer.Scope == "":
		return false, ", no writer information: the report cannot tell whether the evaluations were stored completely"
	case writer.StartedAt.IsZero():
		return false, ", the writer does not say when it started, so it cannot be said to have covered the window"
	case report.Window.Since.Before(writer.StartedAt):
		gap := writer.StartedAt.Sub(report.Window.Since).Truncate(time.Second)
		return false, fmt.Sprintf(", the window opened %s before the writer started: the counters cannot speak about those evaluations", gap)
	case report.Window.Until.After(report.GeneratedAt):
		return false, ", the window ends after the report was produced: the counters cannot speak about evaluations that have not happened yet"
	default:
		return true, fmt.Sprintf(", the writer covered the window (its counters run since %s)", writer.StartedAt.Format(time.RFC3339))
	}
}

// insufficient is the readiness of a report that has no evidence at all.
func insufficient(reason string) ShadowReadiness {
	return ShadowReadiness{
		Status:  ShadowReadinessInsufficientData,
		Summary: "the evidence is too thin to act on: " + reason,
		Reasons: []string{reason},
	}
}

// actualRoute is the route the observed attempts used. It fails when the
// attempts used more than one route: then the route actually used cannot be
// named, and the request is ambiguous rather than matched.
//
// A route is an alias and the provider behind it: the same alias served by two
// providers is two routes.
func actualRoute(usage []store.UsageRecord) (ShadowActualRoute, bool) {
	var (
		out      ShadowActualRoute
		alias    string
		provider string
	)
	for _, ev := range usage {
		if ev.Model == "" {
			return ShadowActualRoute{}, false
		}
		if alias == "" {
			alias, provider = ev.Model, ev.Provider
			continue
		}
		if ev.Model != alias || ev.Provider != provider {
			return ShadowActualRoute{}, false
		}
	}
	if alias == "" {
		return ShadowActualRoute{}, false
	}
	out.Alias = alias
	out.Provider = provider
	return out, true
}

// mismatchCategory names the kind of disagreement. A route is an alias and the
// provider behind it, so a candidate the policy eliminated counts as the route
// that was used only when both name the same provider.
func mismatchCategory(rec store.ShadowDecisionRecord, actual ShadowActualRoute) string {
	if rec.SuggestedAlias == "" {
		return MismatchNoCandidate
	}
	decision, ok := shadowPayload(rec)
	if !ok {
		return MismatchOtherCandidate
	}
	for _, rej := range decision.Rejected {
		if rej.Alias == actual.Alias && rej.Provider == actual.Provider {
			return MismatchRouteRejected
		}
	}
	return MismatchOtherCandidate
}

// shadowMismatch describes one disagreement.
func shadowMismatch(rec store.ShadowDecisionRecord, actual ShadowActualRoute) ShadowMismatch {
	m := ShadowMismatch{
		At:                rec.CreatedAt.UTC(),
		ShadowID:          rec.ShadowID,
		DecisionID:        rec.DecisionID,
		SuggestedAlias:    rec.SuggestedAlias,
		SuggestedProvider: rec.SuggestedProvider,
		ActualAlias:       actual.Alias,
		ActualProvider:    actual.Provider,
		ReasonCode:        rec.ReasonCode,
		Category:          mismatchCategory(rec, actual),
	}
	switch m.Category {
	case MismatchNoCandidate:
		m.Detail = "the policy found no eligible candidate for the request"
	case MismatchRouteRejected:
		m.Detail = "the route actually used was eliminated by the policy"
	default:
		m.Detail = fmt.Sprintf("the policy selected %s instead of the route actually used", routeName(rec.SuggestedAlias, rec.SuggestedProvider))
	}
	return m
}

// routeName names a route the way the report names it: the alias, with the
// provider behind it when there is one.
func routeName(alias, provider string) string {
	if provider == "" {
		return alias
	}
	return alias + " (" + provider + ")"
}

// shadowPayload reads the persisted evaluation. A payload that cannot be read
// is treated as absent: the report says what it knows and nothing more.
//
// A payload that cannot be decoded is not readable, and neither is a payload
// that decodes into nothing: "null" and "{}" are valid JSON that says nothing
// about what the policy evaluated. Such a record cannot be read, so it is
// excluded from the evidence instead of counting as one.
//
// The identity of a decision does not make it one: a payload that names a
// policy version and an id, but holds no result, says nothing about what the
// policy decided and cannot stand in for evidence. A decision that selected a
// route names it, and a decision that selected none leaves behind the reasons
// it eliminated the candidates — that is a decision, and it is read as one.
//
// The payload and the record have to agree about the selection: the
// suggestion the record carries is the one the payload holds. A record that
// contradicts itself cannot be read either.
func shadowPayload(rec store.ShadowDecisionRecord) (routing.Decision, bool) {
	decision, reason := shadowPayloadReason(rec)
	return decision, reason == ""
}

// shadowPayloadReason reads the persisted evaluation and names the reason why
// it cannot be read. The reason is empty when the payload is readable.
//
// The reasons are the ones an operator can act on, so a report says why an
// evaluation is not evidence instead of only that it is not.
func shadowPayloadReason(rec store.ShadowDecisionRecord) (routing.Decision, string) {
	if rec.Payload == "" {
		return routing.Decision{}, UnreadableMissingPayload
	}
	var decision routing.Decision
	if err := json.Unmarshal([]byte(rec.Payload), &decision); err != nil {
		return routing.Decision{}, UnreadableMalformedPayload
	}
	// The payload has to carry the identity of the decision it holds: a
	// payload without a policy version and without an id is not a decision,
	// whatever it decoded into.
	if decision.PolicyVersion == "" || decision.DecisionID == "" {
		return routing.Decision{}, UnreadableNoIdentity
	}
	// The result of a decision is one of two: the route it selected, or the
	// condition that left the request without one. A payload that names both
	// does not say what the policy did, so it cannot stand in for evidence.
	if decision.ContradictsResult() {
		return routing.Decision{}, UnreadableIdentityMismatch
	}
	if !decisionCarriesResult(decision) {
		return routing.Decision{}, UnreadableNoResult
	}
	if decision.SelectedAlias != rec.SuggestedAlias || decision.SelectedProvider != rec.SuggestedProvider {
		return routing.Decision{}, UnreadableIdentityMismatch
	}
	// The record and the payload are two copies of the same evaluation, so
	// they have to agree about the policy that made it and about the reason
	// it gave. A payload that contradicts the record is not a decision the
	// policy made, and it cannot stand in for evidence.
	if decision.PolicyVersion != rec.PolicyVersion {
		return routing.Decision{}, UnreadableIdentityMismatch
	}
	// The shadow id is a third copy of the identity of the evaluation: it is
	// built from the live decision id, so it is the decision id behind the
	// fixed "shadow-" prefix. A record whose shadow id is not exactly that
	// id is a record whose copies were changed together, and the agreement of
	// the other two copies says nothing about it. The id has to be the whole
	// shadow id, not a tail of it: a shadow id that merely ends with the
	// decision id carries an id of its own in front of it, so it is the id of
	// another evaluation. A record without a decision id has no live
	// decision to carry, so there is nothing to check.
	if rec.DecisionID != "" && rec.ShadowID != "shadow-"+rec.DecisionID {
		return routing.Decision{}, UnreadableIdentityMismatch
	}
	// The reason codes of an override are read from every source a record
	// has: a record that says in one of them that the request named its own
	// route is excluded from the evidence either way, so the record and the
	// payload may disagree about them on purpose. A disagreement about any
	// other reason is a damaged record.
	//
	// The reason of the record is the reason of the policy result: the
	// reason of the selected route, or the reason no route was found. The
	// payload carries both, so it is read the same way. A record that lost
	// the reason of a no-route decision contradicts the payload.
	payloadCode, payloadReason := decision.ResultReason()
	if !routing.ReasonCode(rec.ReasonCode).NamesOverride() && !payloadCode.NamesOverride() {
		if string(payloadCode) != rec.ReasonCode || payloadReason != rec.Reason {
			return routing.Decision{}, UnreadableIdentityMismatch
		}
	}
	// The id in the payload is the id of the decision the payload holds, and
	// the record names the live decision the evaluation belongs to. The two
	// are the same id only when the branch reproduced the live decision: a
	// branch that suggested another route has an id of its own, and that is
	// not a contradiction. When the branch did reproduce the live decision,
	// the ids have to be the same.
	if rec.DecisionID != "" && rec.SuggestedAlias == rec.LiveAlias && rec.SuggestedProvider == rec.LiveProvider && decision.DecisionID != rec.DecisionID {
		return routing.Decision{}, UnreadableIdentityMismatch
	}
	return decision, ""
}

// decisionCarriesResult says whether the decision holds the outcome of an
// evaluation and not only the identity of one.
//
// A decision that selected a route names it, and a decision that selected none
// names the condition that left it without one. The candidates the policy
// looked at and the stages it ran are the detail of the evaluation: they are
// there for a decision the policy really made, and they are not an outcome by
// themselves.
//
// An evaluation of a request that was refused before the policy ran holds no
// outcome at all. It stays in the record as the audit trail of the refusal,
// and it is not evidence about the policy: there was no policy result to
// observe.
func decisionCarriesResult(d routing.Decision) bool {
	if d.SelectedAlias != "" || d.SelectedProvider != "" || d.SelectedReasonCode != "" || d.SelectedReason != "" {
		return true
	}
	return d.NoRouteReasonCode != "" || d.NoRouteReason != ""
}

// confidence says how much a sample count supports a conclusion.
func confidence(samples, threshold int) string {
	if threshold > 0 && samples >= threshold {
		return "sufficient"
	}
	return "insufficient_data"
}

// addMetric folds one measurement into a metric summary.
func addMetric(m *ShadowMetric, value int64) {
	m.Samples++
	if m.Samples == 1 {
		m.MinMS = value
		m.MaxMS = value
	} else {
		if value < m.MinMS {
			m.MinMS = value
		}
		if value > m.MaxMS {
			m.MaxMS = value
		}
	}
	m.MeanMS = (m.MeanMS*int64(m.Samples-1) + value) / int64(m.Samples)
}

// addProvenance counts the channel a token count came from.
func addProvenance(counts *map[string]int, provenance string) {
	if provenance == "" {
		return
	}
	if *counts == nil {
		*counts = map[string]int{}
	}
	(*counts)[provenance]++
}

// appendUnique adds a value when it is not in the list yet.
func appendUnique(list []string, value string) []string {
	if value == "" {
		return list
	}
	for _, v := range list {
		if v == value {
			return list
		}
	}
	return append(list, value)
}

// earlier keeps the earlier of two instants.
func earlier(current *time.Time, candidate time.Time) *time.Time {
	if current == nil || candidate.Before(*current) {
		t := candidate.UTC()
		return &t
	}
	return current
}

// later keeps the later of two instants.
func later(current *time.Time, candidate time.Time) *time.Time {
	if current == nil || candidate.After(*current) {
		t := candidate.UTC()
		return &t
	}
	return current
}
