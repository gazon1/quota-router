package routing

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
)

// PolicyVersion identifies the selection policy. Decisions with identical
// inputs, state, and policy version must produce identical output.
const PolicyVersion = "routing.v2"

// Decision is the result of one routing selection. It is machine-readable and
// explains which stages eliminated candidates and what influenced the choice.
type Decision struct {
	// Request is the validated request that was evaluated.
	Request RouteRequest `json:"request"`
	// SelectedAlias is the chosen catalogue alias. Empty when no candidate is
	// eligible.
	SelectedAlias string `json:"selected_alias,omitempty"`
	// SelectedProvider is the provider of the selected alias. Empty when no
	// candidate is eligible.
	SelectedProvider string `json:"selected_provider,omitempty"`
	// SelectedReasonCode is the stable code of the policy result that chose
	// the selected route. Empty when no candidate was eligible.
	SelectedReasonCode ReasonCode `json:"selected_reason_code,omitempty"`
	// SelectedReason explains why the selected route was chosen. It is set
	// where the selector chooses the route, so it always describes the route
	// that won — a rejected request leaves its own reason behind, but that
	// reason says nothing about the route that was picked instead. Empty when
	// no candidate was eligible.
	SelectedReason string `json:"selected_reason,omitempty"`
	// DecisionID is a stable identifier derived from the decision inputs and
	// outcome. Identical inputs, state, and policy version produce the same ID.
	DecisionID string `json:"decision_id"`
	// PolicyVersion identifies the selection policy that produced this decision.
	PolicyVersion string `json:"policy_version"`
	// Reasons describes why the selected candidate was chosen.
	Reasons []string `json:"reasons,omitempty"`
	// Rejected lists candidates eliminated during selection, in evaluation order,
	// with the stage and reason for elimination.
	Rejected []RejectedCandidate `json:"rejected,omitempty"`
	// Stages records per-stage outcomes for explanation.
	Stages []StageOutcome `json:"stages,omitempty"`
	// Candidates is the evaluated candidate set in evaluation order: every
	// candidate the selector looked at, with the stable reason code that
	// decided its fate and the observations the hard checks read. It is empty
	// when the request was rejected before any candidate was evaluated.
	Candidates []CandidateEvaluation `json:"candidates,omitempty"`
	// AffinityInfluenced reports whether session affinity kept the selected
	// candidate.
	AffinityInfluenced bool `json:"affinity_influenced"`
	// ConfiguredPreferenceInfluenced reports whether configured provider/model
	// priority influenced the selected candidate.
	ConfiguredPreferenceInfluenced bool `json:"configured_preference_influenced"`
	// PerformanceInfluenced reports whether performance data influenced the
	// selected candidate among equal-priority candidates.
	PerformanceInfluenced bool `json:"performance_influenced"`
	// Performance explains what the performance preference did with this
	// decision. It is nil when the preference is off, and then it had no
	// effect at all.
	Performance *PerformanceExplanation `json:"performance,omitempty"`
	// OverrideRequested reports whether the request carried a manual override.
	OverrideRequested bool `json:"override_requested"`
	// OverrideApplied reports whether the manual override selected the target.
	OverrideApplied bool `json:"override_applied"`
	// OverrideRejected reports that the request carried a manual override that
	// was refused. A refused override refuses the request: it is never
	// reinterpreted as a request for automatic routing.
	OverrideRejected bool `json:"override_rejected"`
	// OverrideReasonCode is the stable code of the override's outcome:
	// selected_by_override when the target was selected, the refusal's cause
	// when it was not.
	OverrideReasonCode ReasonCode `json:"override_reason_code,omitempty"`
	// OverrideReason explains the override's outcome in prose.
	OverrideReason string `json:"override_reason,omitempty"`
	// NoRouteReasonCode is the stable code of the condition that left the
	// request without a route. It is empty when a route was selected.
	NoRouteReasonCode ReasonCode `json:"no_route_reason_code,omitempty"`
	// NoRouteReason explains that condition in prose.
	NoRouteReason string `json:"no_route_reason,omitempty"`
	// RoutingMode is the effective routing mode the decision was made under.
	// It is the mode the controller was configured with, not a per-request
	// choice, and it is recorded with every decision.
	RoutingMode string `json:"routing_mode"`
	// ConfiguredPriority identifies the configured provider/model priority that
	// influenced selection, when applicable.
	ConfiguredPriority *ConfiguredPriority `json:"configured_priority,omitempty"`
	// UnknownQuotaOptInCode is the stable code of the operator's explicit
	// unknown-quota opt-in, present when the selected route's eligibility rests
	// on it. It is a caveat on the decision, not a result: the route's quota
	// state stays UNKNOWN, and the candidate evaluation reports it as such.
	UnknownQuotaOptInCode ReasonCode `json:"unknown_quota_opt_in_code,omitempty"`
	// UnknownQuotaOptInReason explains the opt-in in prose and names the
	// provider or model the operator accepted.
	UnknownQuotaOptInReason string `json:"unknown_quota_opt_in_reason,omitempty"`
}

// ResultReason returns the reason the decision gives: the reason of the route
// it selected, or the reason it found none.
//
// A decision carries one of the two, never both, so this is the single answer
// to "why did the policy end up here". It is what the shadow record persists
// and what the report compares against the payload, so both sides read the
// reason of a decision the same way.
//
// The shape of the result is checked before a reason is returned: a decision
// that names a selected route and says at the same time that it found none
// does not have a single answer, so it has no reason to give.
func (d Decision) ResultReason() (ReasonCode, string) {
	if d.ContradictsResult() {
		return "", ""
	}
	if d.NoRouteReasonCode != "" || d.NoRouteReason != "" {
		return d.NoRouteReasonCode, d.NoRouteReason
	}
	return d.SelectedReasonCode, d.SelectedReason
}

// ContradictsResult reports whether the decision names a selected route and a
// no-route condition at the same time.
//
// The result of a decision is one of two: the route it selected, or the
// condition that left the request without one. A decision that carries both
// says that a route was chosen and that none was found, so it does not say
// what the policy did and cannot be read as a result.
func (d Decision) ContradictsResult() bool {
	selected := d.SelectedAlias != "" || d.SelectedProvider != "" || d.SelectedReasonCode != "" || d.SelectedReason != ""
	noRoute := d.NoRouteReasonCode != "" || d.NoRouteReason != ""
	return selected && noRoute
}

// setSelected records the route the policy selected and the reason it was
// chosen.
//
// The result of a decision is written in one of two ways, and each of them
// clears the other: a decision carries one result, never both.
func (d *Decision) setSelected(alias, provider string, code ReasonCode, reason string) {
	d.SelectedAlias = alias
	d.SelectedProvider = provider
	d.SelectedReasonCode = code
	d.SelectedReason = reason
	d.NoRouteReasonCode = ""
	d.NoRouteReason = ""
}

// setNoRoute records the condition that left the request without a route.
//
// It clears the selected result for the same reason setSelected clears the
// no-route one: a decision carries one result, never both.
func (d *Decision) setNoRoute(code ReasonCode, reason string) {
	d.NoRouteReasonCode = code
	d.NoRouteReason = reason
	d.SelectedAlias = ""
	d.SelectedProvider = ""
	d.SelectedReasonCode = ""
	d.SelectedReason = ""
}

// RejectedCandidate records why a candidate was eliminated. Transient marks an
// elimination that carries no information about the route itself: an observation
// that is missing or stale, so the route's availability is unknown. A pinned
// session keeps its route through that instead of switching on an event that says
// nothing about the route (see Affinity).
//
// A provider cooldown is deliberately not transient. It is an explicit
// observation that the provider should receive no traffic, which is information
// about the route — holding a session on it would send the conversation's
// requests into the very rate limiting the cooldown exists to avoid.
type RejectedCandidate struct {
	Alias    string `json:"alias"`
	Provider string `json:"provider"`
	Stage    string `json:"stage"`
	// Code is the stable reason code of the elimination. The prose below is
	// for a human and may be reworded; the code is what a consumer branches on.
	Code      ReasonCode `json:"code"`
	Reason    string     `json:"reason"`
	Transient bool       `json:"transient,omitempty"`
}

// StageOutcome summarizes one decision stage.
type StageOutcome struct {
	Stage      string             `json:"stage"`
	Remaining  []string           `json:"remaining"`
	Eliminated []StageElimination `json:"eliminated,omitempty"`
	Note       string             `json:"note,omitempty"`
}

// StageElimination records one candidate eliminated at a stage.
type StageElimination struct {
	Alias  string `json:"alias"`
	Reason string `json:"reason"`
}

// ConfiguredPriority identifies the static priority that influenced selection.
// ModelPriority is omitted when only provider-level priority influenced selection.
type ConfiguredPriority struct {
	Provider         string `json:"provider"`
	ProviderPriority int    `json:"provider_priority"`
	ModelAlias       string `json:"model_alias,omitempty"`
	ModelPriority    *int   `json:"model_priority,omitempty"`
}

// Affinity records the current viable route for a session. It is honored only
// when the candidate still passes all hard constraints and the pin has not
// expired.
//
// ExpiresAt is the pin's lifetime: at or past it the affinity is not read at all
// and the decision is re-evaluated from the full candidate set, which is
// deterministic because it no longer depends on the pin. A zero ExpiresAt is an
// unbounded pin, which the selector refuses for the same reason a stored one
// cannot be unbounded: a route nobody renewed must stop pinning a session.
type Affinity struct {
	SessionID string
	Alias     string
	ExpiresAt time.Time
}

// PerformanceRecord is a measured performance observation for a candidate.
// Performance can only break ties among candidates with equal configured
// priority and only when fresh and statistically meaningful.
//
// The record carries the facts a comparison needs to be honest: which metric
// was measured, over which window, for which task class, and how many
// observations it rests on. Two records are only comparable when those match.
type PerformanceRecord struct {
	Alias string
	// Provider is the provider the summary describes.
	Provider string
	// Score is a comparable performance value where lower is better (for example,
	// latency in milliseconds). Only meaningful when Fresh and Sufficient are true.
	Score      float64
	Fresh      bool
	Sufficient bool
	ObservedAt time.Time
	// Metric is the measurement the score is. Total latency and time to first
	// token are different measurements and are never compared with each other.
	Metric performance.Metric
	// TaskClass is the task class the summary covers. Empty is the aggregate
	// over all task classes.
	TaskClass string
	// Samples is the number of observations the score rests on.
	Samples int
	// Span is how far those observations are spread over time. A sustained
	// decision needs evidence that covers a period, not a burst of requests.
	Span time.Duration
	// Window is the observation window the summary covers.
	Window time.Duration
}

// Selector evaluates routing requests against configuration and runtime state.
type Selector struct {
	Catalogue settings.Catalogue
	// Mode is the routing mode the controller runs in. It decides what the
	// selector is allowed to do: in manual mode it makes no policy-driven
	// selection at all, and in shadow and active mode it selects the route the
	// policy names.
	//
	// The zero value is manual. A selector that was never told a mode must not
	// route automatically, so an unset mode fails to the safe one.
	Mode settings.RoutingMode
}

// mode returns the effective mode, treating an unset mode as manual.
func (s Selector) mode() settings.RoutingMode { return s.Mode.OrDefault() }

// Select chooses a viable model alias for req. The decision is deterministic
// for identical inputs, state, and policy version.
// DefaultQuotaMaxAge is used only when SelectState.QuotaMaxAge is not set.
// Callers should pass an explicit freshness bound derived from polling config;
// the fallback is conservative for direct selector use in tests/tools.
const DefaultQuotaMaxAge = 24 * time.Hour

func (s Selector) Select(req RouteRequest, state SelectState) Decision {
	state.Now = normalizeNow(state.Now)
	if state.QuotaMaxAge <= 0 {
		state.QuotaMaxAge = DefaultQuotaMaxAge
	}
	if state.HealthMaxAge <= 0 {
		state.HealthMaxAge = state.QuotaMaxAge
	}
	mode := s.mode()
	if err := req.Validate(); err != nil {
		// An invalid request is refused before any candidate is looked at, so
		// the decision carries no candidate set: nothing was considered. It
		// carries no result either: the policy never ran, so there is no
		// outcome to report about it.
		d := Decision{
			Request:           req,
			PolicyVersion:     PolicyVersion,
			RoutingMode:       string(mode),
			OverrideRequested: req.Override != nil,
			Reasons:           []string{fmt.Sprintf("request invalid: %v", err)},
		}
		d.DecisionID = decisionID(req, state, d, s.Catalogue)
		return d
	}
	// Manual mode makes no policy-driven selection. The route comes from the
	// explicit override the request carries, and a request without one is
	// answered with the explicit no-route result — never with an automatic
	// selection the caller did not ask for.
	if mode == settings.RoutingModeManual && req.Override == nil {
		d := Decision{
			Request:           req,
			PolicyVersion:     PolicyVersion,
			RoutingMode:       string(mode),
			OverrideRequested: false,
			Reasons:           []string{"routing mode is manual: an explicit route is required"},
		}
		d.setNoRoute(ReasonManualModeNoRoute, "routing mode is manual: an explicit route is required")
		d.DecisionID = decisionID(req, state, d, s.Catalogue)
		return d
	}
	d := s.selectRoute(req, state)
	d.noteUnknownQuotaOptIn(s.Catalogue, state)
	d.Candidates = s.evaluateCandidates(d, state)
	return d
}

// noteUnknownQuotaOptIn records the operator's explicit unknown-quota opt-in on
// the decision when the selected route rests on it.
//
// The opt-in relaxes the quota stage only: the route's quota state stays
// UNKNOWN, the candidate evaluation reports it as such, and the note names what
// the operator accepted. It is recorded only for the situation the opt-in
// covers: a provider that documents no quota source. A route that rests on a
// missing measurement is not one the operator accepted.
func (d *Decision) noteUnknownQuotaOptIn(cfg settings.Catalogue, state SelectState) {
	if d.SelectedAlias == "" {
		return
	}
	m, ok := cfg.ModelAliases[d.SelectedAlias]
	if !ok {
		return
	}
	c := candidate{Alias: d.SelectedAlias, Provider: m.Provider(), Model: m}
	if !quotaOptInAllows(c, cfg, state) {
		return
	}
	d.UnknownQuotaOptInCode = ReasonQuotaUnknownOptIn
	d.UnknownQuotaOptInReason = fmt.Sprintf("unknown subscription quota accepted by explicit opt-in for %q (provider %q): the provider documents no quota source, so the remaining quota is not known", m.Model, m.Provider())
	d.Reasons = append(d.Reasons, d.UnknownQuotaOptInReason)
}

// selectRoute runs the decision stages. Select wraps it, because the evaluated
// candidate set is assembled from what the stages decided and from the state
// they read.
func (s Selector) selectRoute(req RouteRequest, state SelectState) Decision {
	d := Decision{
		Request:           req,
		PolicyVersion:     PolicyVersion,
		RoutingMode:       string(s.mode()),
		OverrideRequested: req.Override != nil,
	}

	candidates, configElim := s.initialCandidates()
	d.addEliminations(&candidates, configElim)
	d.recordStage("configuration", candidates, configElim, "")

	candidates, elim := filterCapabilities(candidates, req)
	d.addEliminations(&candidates, elim)
	d.recordStage("capabilities", candidates, elim, "")

	// A configured local-time window is a hard constraint like a capability, so
	// it is applied here — before the pin is resolved and before any preference
	// ranking. Affinity and manual override both read this candidate set, so
	// neither can reach a model inside an active window.
	candidates, elim = filterAvailability(candidates, state)
	d.addEliminations(&candidates, elim)
	d.recordStage("model_availability", candidates, elim, "")

	// The pin is resolved here, after the durable stages and before the
	// transient ones. A route excluded only by a missing, stale or temporarily
	// cooled observation is still the session's route, and this is the point
	// where that distinction is still recoverable.
	affinityCandidate, affinityApplies := selectAffinity(candidates, req, state)

	candidates, elim = filterHealth(candidates, state)
	d.addEliminations(&candidates, elim)
	d.recordStage("provider_health", candidates, elim, "")

	candidates, elim = filterQuota(candidates, s.Catalogue, req, state)
	d.addEliminations(&candidates, elim)
	d.recordStage("subscription_quota", candidates, elim, "")

	candidates, elim = filterCooldown(candidates, state)
	d.addEliminations(&candidates, elim)
	d.recordStage("temporary_exclusions", candidates, elim, "")

	candidates, elim = filterRequestBudget(candidates, state)
	d.addEliminations(&candidates, elim)
	d.recordStage("request_budget", candidates, elim, "")

	// Manual override is explicit and auditable, but bounded by hard
	// constraints. Evaluate after hard constraints so it cannot bypass them.
	//
	// An override that cannot be honoured refuses the request. It is never
	// reinterpreted as a request for automatic routing: a caller that asked
	// for one specific route must not silently be given another one.
	if req.Override != nil {
		target := strings.TrimSpace(req.Override.ModelAlias)
		provider := strings.TrimSpace(req.Override.Provider)
		targetProvider := ""
		if model, known := s.Catalogue.ModelAliases[target]; known {
			targetProvider = model.Provider()
		}
		if code, reason, ok := s.overrideIdentity(target, provider); !ok {
			d.rejectOverride(code, reason, target, targetProvider)
			d.recordStage("manual_override", candidates, nil, "manual override rejected: "+reason)
			d.DecisionID = decisionID(req, state, d, s.Catalogue)
			return d
		}
		if !containsAlias(candidates, target) {
			// The target exists but did not survive the hard constraints. The
			// stage that eliminated it names the cause.
			code, reason := eliminationOf(d.Rejected, target)
			d.rejectOverride(code, reason, target, targetProvider)
			d.recordStage("manual_override", candidates, nil, "manual override rejected: "+reason)
			d.DecisionID = decisionID(req, state, d, s.Catalogue)
			return d
		}
		if code, reason, ok := overrideAffinityConflict(affinityCandidate, affinityApplies, target, candidates, d.Rejected); !ok {
			d.rejectOverride(code, reason, target, targetProvider)
			d.recordStage("manual_override", candidates, nil, "manual override rejected: "+reason)
			d.DecisionID = decisionID(req, state, d, s.Catalogue)
			return d
		}
		selected := candidateByAlias(candidates, target)
		d.setSelected(selected.Alias, selected.Provider, ReasonSelectedByOverride,
			fmt.Sprintf("manual override selected %q", target))
		d.OverrideApplied = true
		d.OverrideReasonCode = ReasonSelectedByOverride
		d.OverrideReason = d.SelectedReason
		d.Reasons = append(d.Reasons, d.SelectedReason)
		if cp, ok := s.configuredPriority(selected.Alias); ok {
			d.ConfiguredPriority = &cp
		}
		overrideRejected := overrideEliminations(candidates, target)
		d.recordStage("manual_override", []candidate{selected}, overrideRejected, "manual override applied after hard constraints")
		d.Rejected = append(d.Rejected, overrideRejected...)
		d.Performance = s.notConsulted(req, "the manual override selected the route")
		d.DecisionID = decisionID(req, state, d, s.Catalogue)
		return d
	}

	if affinityApplies {
		// The pin decides unless its route is gone for a durable reason: the
		// exclusion then says something about the route, not about the
		// observation, so the session has to move. A transient exclusion says
		// only that this installation cannot currently see the route.
		held, why := false, ""
		if !containsAlias(candidates, affinityCandidate.Alias) {
			held, why = heldThroughTransient(d.Rejected, affinityCandidate.Alias)
		}
		if containsAlias(candidates, affinityCandidate.Alias) || held {
			d.AffinityInfluenced = true
			note := "affinity retained"
			if held {
				// Switching here would rebuild the next model's context over an
				// event that carries no information about the route, which is
				// exactly the mid-turn switch this contract forbids. The pin's
				// expiry bounds how long that patience lasts; a durable exclusion
				// ends it immediately.
				note = "affinity held through transient exclusions"
				d.setSelected(affinityCandidate.Alias, affinityCandidate.Provider, ReasonSelectedByAffinity,
					fmt.Sprintf("session affinity retained route %q held through transient exclusions: %s", affinityCandidate.Alias, why))
			} else {
				d.setSelected(affinityCandidate.Alias, affinityCandidate.Provider, ReasonSelectedByAffinity,
					fmt.Sprintf("session affinity retained viable route %q", affinityCandidate.Alias))
			}
			d.Reasons = append(d.Reasons, d.SelectedReason)
			if cp, ok := s.configuredPriority(affinityCandidate.Alias); ok {
				d.ConfiguredPriority = &cp
			}
			affinityRejected := affinityEliminations(candidates, affinityCandidate.Alias)
			d.recordStage("session_affinity", []candidate{affinityCandidate}, affinityRejected, note)
			d.Rejected = append(d.Rejected, affinityRejected...)
			// The affinity holds the route, so the performance preference is not
			// consulted. The decision says so: an unexplained preference would
			// read like an absent measurement.
			d.Performance = s.notConsulted(req, "the session affinity retained the route")
			d.DecisionID = decisionID(req, state, d, s.Catalogue)
			return d
		}
	}
	d.recordStage("session_affinity", candidates, nil, affinityStageNote(req, state, affinityApplies, d.Rejected))

	rank := s.rankCandidates(candidates, req, state)
	if len(rank.ordered) == 0 {
		d.Reasons = append(d.Reasons, "no eligible candidate after all decision stages")
		d.setNoRoute(ReasonNoEligibleCandidate, "no eligible candidate after all decision stages")
		d.DecisionID = decisionID(req, state, d, s.Catalogue)
		return d
	}

	selected := rank.ordered[0]
	d.setSelected(selected.Alias, selected.Provider, ReasonSelectedByPreference, rank.selection)
	d.ConfiguredPreferenceInfluenced = rank.prefInfluenced
	d.PerformanceInfluenced = rank.perfInfluenced
	d.Performance = rank.performance
	d.Reasons = append(d.Reasons, rank.reasons...)
	if cp, ok := s.configuredPriority(selected.Alias); ok {
		d.ConfiguredPriority = &cp
	}
	d.recordStage("configured_preference", rank.ordered, nil, "ranked by configured preference")
	d.recordStage("performance_preference", rank.ordered, nil, performanceStageNote(rank.performance))
	d.recordStage("tie_break", rank.ordered, nil, "stable alias ordering")
	d.DecisionID = decisionID(req, state, d, s.Catalogue)
	return d
}

// SelectState carries runtime state needed for selection. It is caller-owned;
// the selector does not mutate it.
type SelectState struct {
	// Now is the evaluation time. Zero means time.Now().UTC().
	Now time.Time
	// Quota holds latest quota snapshots keyed by provider.
	Quota map[string]quota.Snapshot
	// Health holds latest provider health keyed by provider.
	Health map[string]quota.ProviderState
	// Affinity holds current session affinity, if any.
	Affinity *Affinity
	// Performance holds optional performance records keyed by alias.
	Performance map[string]PerformanceRecord
	// PerformanceHysteresis is the session's performance state: the route
	// performance prefers, the candidate ahead of it and since when, and the
	// cooldown after the last switch. It is the zero value when the session
	// has no performance state.
	PerformanceHysteresis PerformanceHysteresis
	// PerformanceTruncated reports that the performance evidence is not the
	// whole window: the read hit its limit, or the analysis dropped groups.
	// Such evidence may not be compared: the preference keeps the route the
	// session has and waits for a complete read.
	PerformanceTruncated bool
	// QuotaMaxAge bounds how old a quota snapshot may be to be acted on. Zero
	// fails closed: quota.StateAt treats non-positive max age as unknown. The
	// server sets this from polling interval (3*interval); direct callers should
	// set it explicitly.
	QuotaMaxAge time.Duration
	// HealthMaxAge bounds how old a provider health observation may be to be
	// acted on. Zero defaults to QuotaMaxAge.
	HealthMaxAge time.Duration

	// BudgetPolicy is the configured local daily request budget policy. A zero
	// value means no budgets are configured.
	BudgetPolicy budget.Policy
	// RequestBudgetPolicy is an alias for BudgetPolicy.
	RequestBudgetPolicy budget.Policy

	// BudgetPeriod is the current budget period.
	BudgetPeriod budget.Period
	// RequestBudgetPeriod is an alias for BudgetPeriod.
	RequestBudgetPeriod budget.Period

	// BudgetProviderCounts holds admitted counts keyed by canonical provider.
	BudgetProviderCounts map[string]int64
	// RequestBudgetProviderCounts is an alias.
	RequestBudgetProviderCounts map[string]int64

	// BudgetModelCounts holds admitted counts keyed by canonical provider/model.
	BudgetModelCounts map[string]int64
	// RequestBudgetModelCounts is an alias.
	RequestBudgetModelCounts map[string]int64

	// BudgetErr reports a read failure for the budget snapshot. A non-nil
	// error means counts are unverifiable.
	BudgetErr error
	// RequestBudgetErr is an alias.
	RequestBudgetErr error
}

type candidate struct {
	Alias    string
	Provider string
	Model    settings.Model
}

func normalizeNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}

func (s Selector) initialCandidates() ([]candidate, []RejectedCandidate) {
	aliases := make([]string, 0, len(s.Catalogue.ModelAliases))
	for alias := range s.Catalogue.ModelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	out := make([]candidate, 0, len(aliases))
	var elim []RejectedCandidate
	for _, alias := range aliases {
		m := s.Catalogue.ModelAliases[alias]
		if !m.IsEnabled() {
			elim = append(elim, RejectedCandidate{Alias: alias, Provider: m.Provider(), Stage: "configuration", Code: ReasonModelDisabled, Reason: "model disabled"})
			continue
		}
		if !s.Catalogue.ProviderEnabled(m.Provider()) {
			elim = append(elim, RejectedCandidate{Alias: alias, Provider: m.Provider(), Stage: "configuration", Code: ReasonProviderDisabled, Reason: "provider disabled"})
			continue
		}
		out = append(out, candidate{Alias: alias, Provider: m.Provider(), Model: m})
	}
	return out, elim
}

func (d *Decision) addEliminations(candidates *[]candidate, elim []RejectedCandidate) {
	if len(elim) == 0 {
		return
	}
	d.Rejected = append(d.Rejected, elim...)
	kept := make([]candidate, 0, len(*candidates))
	rejected := map[string]bool{}
	for _, e := range elim {
		rejected[e.Alias] = true
	}
	for _, c := range *candidates {
		if !rejected[c.Alias] {
			kept = append(kept, c)
		}
	}
	*candidates = kept
}

func (d *Decision) recordStage(stage string, remaining []candidate, elim []RejectedCandidate, note string) {
	out := StageOutcome{Stage: stage, Note: note, Remaining: aliasesOf(remaining)}
	for _, e := range elim {
		out.Eliminated = append(out.Eliminated, StageElimination{Alias: e.Alias, Reason: e.Reason})
	}
	d.Stages = append(d.Stages, out)
}

func aliasesOf(cs []candidate) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Alias)
	}
	return out
}

// requestBudgetPolicy returns the configured budget policy, checking aliases.
func (s SelectState) requestBudgetPolicy() budget.Policy {
	if s.BudgetPolicy.Limited() {
		return s.BudgetPolicy
	}
	if s.RequestBudgetPolicy.Limited() {
		return s.RequestBudgetPolicy
	}
	// Even an unlimited (empty) policy may be configured with zero caps? Limited()
	// covers any caps. If neither limited, return whichever non-zero.
	if len(s.BudgetPolicy.Providers) > 0 || len(s.BudgetPolicy.Models) > 0 || s.BudgetPolicy.Timezone != "" {
		return s.BudgetPolicy
	}
	if len(s.RequestBudgetPolicy.Providers) > 0 || len(s.RequestBudgetPolicy.Models) > 0 || s.RequestBudgetPolicy.Timezone != "" {
		return s.RequestBudgetPolicy
	}
	return s.BudgetPolicy
}

func (s SelectState) requestBudgetPeriod() budget.Period {
	if !s.BudgetPeriod.Start.IsZero() {
		return s.BudgetPeriod
	}
	return s.RequestBudgetPeriod
}

func (s SelectState) requestBudgetProviderCounts() map[string]int64 {
	if s.BudgetProviderCounts != nil {
		return s.BudgetProviderCounts
	}
	return s.RequestBudgetProviderCounts
}

func (s SelectState) requestBudgetModelCounts() map[string]int64 {
	if s.BudgetModelCounts != nil {
		return s.BudgetModelCounts
	}
	return s.RequestBudgetModelCounts
}

func (s SelectState) requestBudgetErr() error {
	if s.BudgetErr != nil {
		return s.BudgetErr
	}
	return s.RequestBudgetErr
}
