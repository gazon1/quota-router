package routing

import (
	"fmt"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
)

func filterCapabilities(cs []candidate, req RouteRequest) ([]candidate, []RejectedCandidate) {
	required := requirementsFromRequest(req)
	var elim []RejectedCandidate
	for _, c := range cs {
		if !required.SatisfiedBy(c.Model) {
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "capabilities", Code: ReasonCapabilityMismatch, Reason: capabilityReason(required, c.Model)})
		}
	}
	return cs, elim
}

// filterEntitlement applies the account entitlement as a hard constraint. An
// entitlement the operator declared authorizes only when it is granted; an
// entitlement nobody declared keeps the behaviour of configurations that
// predate the entitlement.
func filterEntitlement(cs []candidate, cfg settings.Catalogue) ([]candidate, []RejectedCandidate) {
	var elim []RejectedCandidate
	for _, c := range cs {
		id := c.Model.Identity()
		if id.Model == "" {
			continue
		}
		v := cfg.EntitlementVerdict(id.Provider, id.Model)
		if v.Allows() {
			continue
		}
		code := ReasonEntitlementDenied
		reason := "entitlement denied"
		if v.Declared && v.State == settings.EntitlementUnknown {
			code = ReasonEntitlementUnknown
			reason = "entitlement unknown"
		}
		elim = append(elim, RejectedCandidate{
			Alias:    c.Alias,
			Provider: c.Provider,
			Stage:    "entitlement",
			Code:     code,
			Reason:   reason,
		})
	}
	return cs, elim
}

func requirementsFromRequest(req RouteRequest) settings.Requirements {
	r := settings.Requirements{}
	if req.Capabilities != nil {
		r.Streaming = req.Capabilities.Streaming
		r.ToolCalling = req.Capabilities.ToolCalling
		r.StructuredOutput = req.Capabilities.StructuredOutput
	}
	if req.TaskClass != "" {
		r.Tasks = []string{string(req.TaskClass)}
	}
	return r
}

func capabilityReason(req settings.Requirements, m settings.Model) string {
	var missing []string
	if req.Streaming && !m.Capabilities.Streaming.Supported() {
		missing = append(missing, "streaming")
	}
	if req.ToolCalling && !m.Capabilities.ToolCalling.Supported() {
		missing = append(missing, "tool_calling")
	}
	if req.StructuredOutput && !m.Capabilities.StructuredOutput.Supported() {
		missing = append(missing, "structured_output")
	}
	for _, want := range req.Tasks {
		ok := false
		for _, have := range m.Tasks {
			if have == want {
				ok = true
				break
			}
		}
		if !ok {
			missing = append(missing, "task:"+want)
		}
	}
	if len(missing) == 0 {
		return "capability requirements not satisfied"
	}
	return "missing required capabilities: " + strings.Join(missing, ", ")
}

// filterAvailability excludes a model inside its configured recurring
// unavailable window. The window is the operator's explicit "do not send traffic
// here now", evaluated at the decision's own instant, so a model is ineligible
// for exactly as long as it holds and needs no background job to come back: the
// next decision reads the clock again.
//
// The rejection is durable for affinity's purposes. Holding a session on a model
// that policy says must not receive traffic would send the whole conversation
// into the very window the schedule exists to avoid.
func filterAvailability(cs []candidate, state SelectState) ([]candidate, []RejectedCandidate) {
	var elim []RejectedCandidate
	for _, c := range cs {
		w, ok := c.Model.Unavailable.WindowAt(state.Now)
		if !ok {
			continue
		}
		elim = append(elim, RejectedCandidate{
			Alias:    c.Alias,
			Provider: c.Provider,
			Stage:    "model_availability",
			Code:     ReasonModelUnavailableWindow,
			Reason:   fmt.Sprintf("model unavailable by configured schedule (%s %s): %s", c.Model.Unavailable.Timezone, w, state.Now.UTC().Format(time.RFC3339)),
		})
	}
	return cs, elim
}

func filterHealth(cs []candidate, state SelectState) ([]candidate, []RejectedCandidate) {
	var elim []RejectedCandidate
	for _, c := range cs {
		h, ok := state.Health[c.Provider]
		if !ok {
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "provider_health", Code: ReasonHealthNotObserved, Reason: "provider health unknown", Transient: true})
			continue
		}
		switch quota.ClassifyHealth(h.ObservedAt, state.Now, state.HealthMaxAge) {
		case quota.HealthNotObserved:
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "provider_health", Code: ReasonHealthNotObserved, Reason: "provider health not observed", Transient: true})
			continue
		case quota.HealthStale:
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "provider_health", Code: ReasonHealthStale, Reason: "provider health stale", Transient: true})
			continue
		}
		if h.Health == quota.Unavailable {
			reason := "provider unavailable"
			if r := h.Reason(); r != "" {
				reason += ": " + string(r)
			}
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "provider_health", Code: ReasonProviderUnavailable, Reason: reason})
			continue
		}
		if h.Health == quota.HealthUnknown {
			reason := "provider health unknown"
			if r := h.Reason(); r != "" {
				reason += ": " + string(r)
			}
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "provider_health", Code: ReasonHealthUnknown, Reason: reason, Transient: true})
			continue
		}
		// Degraded is allowed by explicit policy: it is not unavailable. The
		// reason is kept in health state for explanation, but it does not
		// eliminate the candidate.
	}
	return cs, elim
}

func filterQuota(cs []candidate, cfg settings.Catalogue, req RouteRequest, state SelectState) ([]candidate, []RejectedCandidate) {
	var elim []RejectedCandidate
	for _, c := range cs {
		// The operator's explicit opt-in accepts a provider that documents no
		// quota source at all. It relaxes this stage only: the quota state
		// stays UNKNOWN, and every other hard constraint still applies.
		if quotaOptInAllows(c, cfg, state) {
			continue
		}
		snap, ok := state.Quota[c.Provider]
		if !ok {
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "subscription_quota", Code: ReasonQuotaNotObserved, Reason: "quota unknown: not observed", Transient: true})
			continue
		}
		st, reason := snap.StateAt(state.Now, quotaFreshness(state))
		switch st {
		case quota.Exhausted:
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "subscription_quota", Code: ReasonQuotaExhausted, Reason: "subscription quota exhausted"})
		case quota.QuotaUnknown:
			r := "quota unknown"
			if reason != "" {
				r += ": " + string(reason)
			}
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "subscription_quota", Code: ReasonQuotaUnknown, Reason: r, Transient: true})
		case quota.LowQuota, quota.Available:
			if reserveApplies(req, cfg) && belowReserve(snap, cfg.Routing.ReserveFraction) {
				elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "subscription_quota", Code: ReasonQuotaReserved, Reason: fmt.Sprintf("remaining quota reserved for %s workload (reserve %.0f%%)", req.TaskClass, cfg.Routing.ReserveFraction*100)})
			}
		default:
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "subscription_quota", Code: ReasonQuotaIneligible, Reason: fmt.Sprintf("quota state %q not eligible", st)})
		}
	}
	return cs, elim
}

func quotaFreshness(state SelectState) time.Duration {
	// Zero fails closed via quota.StateAt: an unset freshness bound must not
	// accept stale quota as available.
	return state.QuotaMaxAge
}

// quotaUnknownReason reports why the candidate's provider has an unknown
// subscription quota, or "" when the quota is known or was never observed.
//
// A provider nobody observed is not a provider with an unsupported quota: the
// two are different facts, and only the second one may be accepted by an
// operator's opt-in.
func quotaUnknownReason(c candidate, state SelectState) quota.UnknownReason {
	snap, ok := state.Quota[c.Provider]
	if !ok {
		return ""
	}
	st, reason := snap.StateAt(state.Now, quotaFreshness(state))
	if st != quota.QuotaUnknown {
		return ""
	}
	return reason
}

// quotaOptInAllows reports whether the operator's explicit opt-in may carry
// this candidate.
//
// The opt-in accepts one situation only: a provider that documents no quota
// source at all (UnsupportedNoQuotaAPI). A stale, transient, malformed or
// not-yet-observed quota is a missing measurement, not an accepted one: the
// operator accepted an unknown subscription limit, not an unchecked quota.
// Every stage of the decision reads this one rule, so an ordinary selection, a
// manual override and a session affinity cannot disagree about it.
func quotaOptInAllows(c candidate, cfg settings.Catalogue, state SelectState) bool {
	if !cfg.Routing.AllowsUnknownQuota(c.Provider, c.Model.Model) {
		return false
	}
	return quotaUnknownReason(c, state) == quota.UnsupportedNoQuotaAPI
}

func reserveApplies(req RouteRequest, cfg settings.Catalogue) bool {
	if cfg.Routing.ReserveFraction <= 0 {
		return false
	}
	switch req.TaskClass {
	case TaskCoding, TaskReasoning:
		return true
	default:
		return false
	}
}

func belowReserve(snap quota.Snapshot, reserve float64) bool {
	if reserve <= 0 {
		return false
	}
	for _, w := range snap.Windows {
		if w.Remaining == nil || w.Limit == nil || *w.Limit <= 0 {
			continue
		}
		if *w.Remaining <= *w.Limit*reserve {
			return true
		}
	}
	return false
}

// filterCooldown excludes a provider that routing policy has cooled down. The
// rejection is durable for affinity's purposes even though the cooldown itself
// expires: a cooldown is an explicit decision that this provider should receive
// no traffic, not an absence of information about it. Holding a session on a
// cooled provider would send a whole conversation's requests into the rate
// limiting the cooldown exists to avoid.
func filterCooldown(cs []candidate, state SelectState) ([]candidate, []RejectedCandidate) {
	var elim []RejectedCandidate
	for _, c := range cs {
		h, ok := state.Health[c.Provider]
		if !ok {
			continue
		}
		if h.CooldownActive(state.Now) {
			until := h.CooldownUntil.UTC().Format(time.RFC3339)
			elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "temporary_exclusions", Code: ReasonProviderCooldown, Reason: "provider in cooldown until " + until})
		}
	}
	return cs, elim
}

func filterRequestBudget(cs []candidate, state SelectState) ([]candidate, []RejectedCandidate) {
	snap := state.RequestBudget
	if snap == nil {
		return cs, nil
	}
	policy := snap.Policy
	if !policy.Limited() {
		return cs, nil
	}
	period := snap.Period
	reset := period.End
	readErr := snap.ReadError
	providerCounts := snap.Counts.Providers
	modelCounts := snap.Counts.Models
	periodInvalid := snap.Period.Start.IsZero() || !snap.Period.Start.Before(snap.Period.End)
	countsUnknown := providerCounts == nil || modelCounts == nil || periodInvalid

	var elim []RejectedCandidate
	for _, c := range cs {
		id := c.Model.Identity()
		providerLimit, hasProvider := policy.ProviderLimit(id.Provider)
		modelLimit, hasModel := policy.ModelLimit(id)
		if !hasProvider && !hasModel {
			continue
		}
		unverifiable := readErr != nil || countsUnknown
		if unverifiable {
			reason := "request budget unverifiable: count snapshot unavailable"
			elim = append(elim, RejectedCandidate{
				Alias:    c.Alias,
				Provider: c.Provider,
				Stage:    "request_budget",
				Code:     ReasonRequestBudgetUnverifiable,
				Reason:   fmt.Sprintf("%s (resets %s)", reason, reset.UTC().Format(time.RFC3339)),
			})
			continue
		}
		var providerPtr, modelPtr *int
		if hasProvider {
			v := providerLimit
			providerPtr = &v
		}
		if hasModel {
			v := modelLimit
			modelPtr = &v
		}
		pc := providerCounts[id.Provider]
		mc := modelCounts[id.Key()]
		res := budget.Decide(pc, mc, providerPtr, modelPtr)
		if !res.Admitted {
			code := ReasonRequestBudgetExhausted
			stageReason := "request budget exhausted"
			if res.Reason == budget.ReasonModelLimit {
				stageReason = "request budget exhausted: model daily limit"
			} else if res.Reason == budget.ReasonProviderLimit {
				stageReason = "request budget exhausted: provider daily limit"
			}
			elim = append(elim, RejectedCandidate{
				Alias:    c.Alias,
				Provider: c.Provider,
				Stage:    "request_budget",
				Code:     code,
				Reason:   fmt.Sprintf("%s (resets %s)", stageReason, reset.UTC().Format(time.RFC3339)),
			})
		}
	}
	return cs, elim
}

func containsAlias(cs []candidate, alias string) bool {
	for _, c := range cs {
		if c.Alias == alias {
			return true
		}
	}
	return false
}

func candidateByAlias(cs []candidate, alias string) candidate {
	for _, c := range cs {
		if c.Alias == alias {
			return c
		}
	}
	return candidate{}
}

func overrideEliminations(cs []candidate, selected string) []RejectedCandidate {
	var elim []RejectedCandidate
	for _, c := range cs {
		if c.Alias == selected {
			continue
		}
		elim = append(elim, RejectedCandidate{Alias: c.Alias, Provider: c.Provider, Stage: "manual_override", Code: ReasonNotSelectedByOverride, Reason: "not selected by manual override"})
	}
	return elim
}
