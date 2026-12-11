package routing

import (
	"sort"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
)

// CandidateEvaluation is what the selector did with one candidate: the order it
// was evaluated in, whether it was eligible and whether it was chosen, the
// stable reason code that decided its fate, and the observations the hard
// checks read.
//
// It carries values, not provider payloads: the quota state, the health state
// and the cooldown are the numbers the decision was made on, copied so the
// decision can be reconstructed later without the observation rows still
// existing. A value that was not observed stays empty — it is never filled in
// with a zero or with a healthy-looking default.
type CandidateEvaluation struct {
	// Alias is the catalogue alias that was evaluated.
	Alias string `json:"alias"`
	// Provider is the provider the alias belongs to.
	Provider string `json:"provider"`
	// Ordinal is the evaluation order, 1-based, in the catalogue's stable alias
	// order — the order the selector considered the candidates in. It is not the
	// preference ranking: which candidate won is the Selected flag and the
	// reason code.
	Ordinal int `json:"ordinal"`
	// Selected reports whether this candidate is the route the decision chose.
	Selected bool `json:"selected"`
	// Eligible reports whether the candidate satisfied every hard constraint.
	// A candidate eliminated by a preference stage (a manual override, the
	// session pin) was eligible and merely not chosen.
	Eligible bool `json:"eligible"`
	// EliminatedStage is the stage that eliminated the candidate, empty when
	// it was not eliminated.
	EliminatedStage string `json:"eliminated_stage,omitempty"`
	// ReasonCode is the stable code of the decision about this candidate.
	ReasonCode ReasonCode `json:"reason_code"`
	// Reason is the human-readable explanation behind the code.
	Reason string `json:"reason,omitempty"`
	// Transient marks an elimination that says nothing about the route itself:
	// the observation was missing or stale.
	Transient bool `json:"transient,omitempty"`

	// QuotaState is the quota state the decision acted on, empty when the
	// provider carried no quota observation at all.
	QuotaState string `json:"quota_state,omitempty"`
	// QuotaUnknownReason explains a QuotaState of UNKNOWN, empty otherwise.
	QuotaUnknownReason string `json:"quota_unknown_reason,omitempty"`
	// QuotaObservedAt is when the quota observation was taken.
	QuotaObservedAt *time.Time `json:"quota_observed_at,omitempty"`
	// QuotaResetAt is the soonest reset among the quota windows the decision
	// read.
	QuotaResetAt *time.Time `json:"quota_reset_at,omitempty"`

	// HealthState is the actionable health state the decision acted on, empty
	// when the provider carried no health observation at all.
	HealthState string `json:"health_state,omitempty"`
	// HealthReason is the closed health reason behind the state.
	HealthReason string `json:"health_reason,omitempty"`
	// HealthObservedAt is when the health observation was taken.
	HealthObservedAt *time.Time `json:"health_observed_at,omitempty"`
	// CooldownUntil is when the provider's cooldown expires, when it has one.
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`

	// Request budget fields.
	RequestBudgetLimit     *int       `json:"request_budget_limit,omitempty"`
	RequestBudgetAdmitted  int64      `json:"request_budget_admitted,omitempty"`
	RequestBudgetRemaining *int       `json:"request_budget_remaining,omitempty"`
	RequestBudgetResetAt   *time.Time `json:"request_budget_reset_at,omitempty"`
	RequestBudgetTimezone  string     `json:"request_budget_timezone,omitempty"`

	RequestBudgetProviderLimit     *int  `json:"request_budget_provider_limit,omitempty"`
	RequestBudgetProviderAdmitted  int64 `json:"request_budget_provider_admitted,omitempty"`
	RequestBudgetProviderRemaining *int  `json:"request_budget_provider_remaining,omitempty"`

	RequestBudgetModelLimit     *int  `json:"request_budget_model_limit,omitempty"`
	RequestBudgetModelAdmitted  int64 `json:"request_budget_model_admitted,omitempty"`
	RequestBudgetModelRemaining *int  `json:"request_budget_model_remaining,omitempty"`
}

// stageEligibility says what an elimination at one stage means for the
// candidate: a hard stage means the candidate was not eligible, a preference
// stage means it was eligible and merely not chosen.
//
// The classification is explicit in both directions. An unknown stage is
// reported as unknown rather than assumed to be a preference: a stage nobody
// classified cannot be called "eligible", and history that claims a candidate
// was eligible because its stage was missing from a table is worse than
// history that says the opposite.
func stageEligibility(stage string) (eligible bool, known bool) {
	switch stage {
	case "configuration", "capabilities", "model_availability", "provider_health",
		"subscription_quota", "temporary_exclusions", "request_budget":
		return false, true
	case "manual_override", "session_affinity":
		return true, true
	}
	return false, false
}

// evaluateCandidates assembles the evaluated candidate set of one decision.
//
// It covers every alias in the catalogue, because the selector looked at every
// one of them: an alias it dropped at the configuration stage was evaluated
// and rejected. Candidates the selector never reached do not appear — an
// invalid request evaluates nothing at all.
func (s Selector) evaluateCandidates(d Decision, state SelectState) []CandidateEvaluation {
	aliases := make([]string, 0, len(s.Catalogue.ModelAliases))
	for alias := range s.Catalogue.ModelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	rejected := make(map[string]RejectedCandidate, len(d.Rejected))
	for _, r := range d.Rejected {
		rejected[r.Alias] = r
	}

	out := make([]CandidateEvaluation, 0, len(aliases))
	for i, alias := range aliases {
		m := s.Catalogue.ModelAliases[alias]
		ev := CandidateEvaluation{
			Alias:    alias,
			Provider: m.Provider(),
			Ordinal:  i + 1,
		}
		switch {
		case alias == d.SelectedAlias:
			ev.Selected = true
			ev.Eligible = true
			// The selected candidate carries the explanation of why this route
			// was chosen — not the decision's first reason, which may describe a
			// rejected request that says nothing about this route.
			ev.ReasonCode = d.SelectedReasonCode
			ev.Reason = d.SelectedReason
		default:
			if r, ok := rejected[alias]; ok {
				ev.EliminatedStage = r.Stage
				ev.ReasonCode = r.Code
				ev.Reason = r.Reason
				ev.Transient = r.Transient
				eligible, known := stageEligibility(r.Stage)
				if !known {
					// A stage the classification table does not know is a bug
					// in the selector, and the tests fail on it. Until then the
					// candidate counts as not eligible: an elimination nobody
					// classified must not read as a preference.
					eligible = false
				}
				ev.Eligible = eligible
			} else {
				ev.Eligible = true
				ev.ReasonCode = ReasonEligibleNotSelected
			}
		}
		fillObservations(&ev, state)
		fillRequestBudget(&ev, s.Catalogue, state)
		out = append(out, ev)
	}
	return out
}

// fillObservations copies the quota and health values the decision acted on.
// A provider with no observation keeps empty fields: absent is not zero and
// not healthy.

// fillRequestBudget copies the local request budget values the decision acted on.
func fillRequestBudget(ev *CandidateEvaluation, cfg settings.Catalogue, state SelectState) {
	snap := state.RequestBudget
	if snap == nil || !snap.Policy.Limited() {
		return
	}
	m, ok := cfg.ModelAliases[ev.Alias]
	if !ok {
		return
	}
	id := m.Identity()
	loc := time.UTC
	if snap.Policy.Timezone != "" {
		if l, err := time.LoadLocation(snap.Policy.Timezone); err == nil {
			loc = l
		}
	}
	period := snap.Period
	if period.Start.IsZero() || period.End.IsZero() {
		period = budget.PeriodAt(state.Now, loc)
	}
	providerCounts := snap.Counts.Providers
	modelCounts := snap.Counts.Models

	providerLimit, hasProvider := snap.Policy.ProviderLimit(id.Provider)
	modelLimit, hasModel := snap.Policy.ModelLimit(id)
	if !hasProvider && !hasModel {
		return
	}

	if hasProvider {
		v := providerLimit
		ev.RequestBudgetProviderLimit = &v
		admitted := int64(0)
		if providerCounts != nil {
			admitted = providerCounts[id.Provider]
		}
		ev.RequestBudgetProviderAdmitted = admitted
		ev.RequestBudgetProviderRemaining = budget.Remaining(&v, admitted)
	}
	if hasModel {
		v := modelLimit
		ev.RequestBudgetModelLimit = &v
		admitted := int64(0)
		if modelCounts != nil {
			admitted = modelCounts[id.Key()]
		}
		ev.RequestBudgetModelAdmitted = admitted
		ev.RequestBudgetModelRemaining = budget.Remaining(&v, admitted)
	}

	// Preserve existing single-scope fields as the limiting scope: model when
	// configured, otherwise provider.
	if hasModel {
		v := modelLimit
		ev.RequestBudgetLimit = &v
		admitted := int64(0)
		if modelCounts != nil {
			admitted = modelCounts[id.Key()]
		}
		ev.RequestBudgetAdmitted = admitted
		ev.RequestBudgetRemaining = budget.Remaining(&v, admitted)
	} else if hasProvider {
		v := providerLimit
		ev.RequestBudgetLimit = &v
		admitted := int64(0)
		if providerCounts != nil {
			admitted = providerCounts[id.Provider]
		}
		ev.RequestBudgetAdmitted = admitted
		ev.RequestBudgetRemaining = budget.Remaining(&v, admitted)
	}
	t := period.End.UTC()
	ev.RequestBudgetResetAt = &t
	ev.RequestBudgetTimezone = snap.Policy.Timezone
	if ev.RequestBudgetTimezone == "" {
		ev.RequestBudgetTimezone = "UTC"
	}
}

func fillObservations(ev *CandidateEvaluation, state SelectState) {
	if snap, ok := state.Quota[ev.Provider]; ok {
		st, reason := snap.StateAt(state.Now, quotaFreshness(state))
		ev.QuotaState = string(st)
		if reason != "" {
			ev.QuotaUnknownReason = string(reason)
		}
		if !snap.ObservedAt.IsZero() {
			t := snap.ObservedAt.UTC()
			ev.QuotaObservedAt = &t
		}
		if reset := soonestReset(snap.Windows); reset != nil {
			ev.QuotaResetAt = reset
		}
	}
	hs, ok := state.Health[ev.Provider]
	if !ok {
		return
	}
	health, reason := actionableHealth(hs, state.Now, state.HealthMaxAge)
	ev.HealthState = health
	ev.HealthReason = reason
	if !hs.ObservedAt.IsZero() {
		t := hs.ObservedAt.UTC()
		ev.HealthObservedAt = &t
	}
	if !hs.CooldownUntil.IsZero() {
		t := hs.CooldownUntil.UTC()
		ev.CooldownUntil = &t
	}
}

// actionableHealth is the health state a consumer may act on at now, with the
// reason behind it. A stale or unobserved observation is UNKNOWN, never the
// healthy-looking state it happened to carry.
func actionableHealth(hs quota.ProviderState, now time.Time, maxAge time.Duration) (string, string) {
	switch quota.ClassifyHealth(hs.ObservedAt, now, maxAge) {
	case quota.HealthNotObserved:
		return string(quota.HealthUnknown), string(quota.ReasonNotProbed)
	case quota.HealthStale:
		return string(quota.HealthUnknown), string(quota.StaleObservation)
	}
	return string(hs.Health), string(hs.Reason())
}

// soonestReset is the earliest reset among the quota windows, nil when no
// window reported one.
func soonestReset(ws []quota.Window) *time.Time {
	var out *time.Time
	for _, w := range ws {
		if w.ResetsAt.IsZero() {
			continue
		}
		t := w.ResetsAt.UTC()
		if out == nil || t.Before(*out) {
			out = &t
		}
	}
	return out
}
