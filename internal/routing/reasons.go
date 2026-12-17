package routing

// ReasonCode is the stable, machine-readable half of an explanation. The prose
// in RejectedCandidate.Reason is written for a human and may be reworded; the
// code is the contract a consumer branches on, so it changes only together with
// the policy version.
//
// The vocabulary is closed. A code that is not listed here is a bug, not an
// extension point: a consumer must be able to treat an unknown code as "some
// other reason" without guessing what it means.
type ReasonCode string

const (
	// ReasonSelectedByPreference means the candidate won the configured and
	// request preference ranking.
	ReasonSelectedByPreference ReasonCode = "selected_by_preference"
	// ReasonSelectedByOverride means a manual override chose the candidate.
	ReasonSelectedByOverride ReasonCode = "selected_by_override"
	// ReasonSelectedByAffinity means the session's route pin kept the candidate.
	ReasonSelectedByAffinity ReasonCode = "selected_by_affinity"
	// ReasonEligibleNotSelected means the candidate satisfied every hard
	// constraint but lost the preference ranking.
	ReasonEligibleNotSelected ReasonCode = "eligible_not_selected"
	// ReasonNotSelectedByOverride means a manual override chose another route.
	ReasonNotSelectedByOverride ReasonCode = "not_selected_by_override"
	// ReasonNotSelectedByAffinity means the session's route pin chose another
	// route.
	ReasonNotSelectedByAffinity ReasonCode = "not_selected_by_affinity"

	// ReasonModelDisabled means the alias is disabled in the catalogue.
	ReasonModelDisabled ReasonCode = "model_disabled"
	// ReasonProviderDisabled means the alias belongs to a provider disabled
	// by operator configuration.
	ReasonProviderDisabled ReasonCode = "provider_disabled"
	// ReasonCapabilityMismatch means the model lacks a required capability or
	// task class.
	ReasonCapabilityMismatch ReasonCode = "capability_mismatch"
	// ReasonModelUnavailableWindow means the model is inside its configured
	// recurring unavailable window.
	ReasonModelUnavailableWindow ReasonCode = "model_unavailable_window"

	// ReasonEntitlementDenied means the account's entitlement for the model was
	// explicitly denied.
	ReasonEntitlementDenied ReasonCode = "entitlement_denied"
	// ReasonEntitlementUnknown means the account's entitlement for the model
	// was not established.
	ReasonEntitlementUnknown ReasonCode = "entitlement_unknown"

	// ReasonHealthNotObserved means the provider carries no health observation.
	ReasonHealthNotObserved ReasonCode = "health_not_observed"
	// ReasonHealthStale means the health observation is older than the
	// freshness bound and cannot be acted on.
	ReasonHealthStale ReasonCode = "health_stale"
	// ReasonProviderUnavailable means the provider reported itself unavailable.
	ReasonProviderUnavailable ReasonCode = "provider_unavailable"
	// ReasonHealthUnknown means the provider's health state is UNKNOWN.
	ReasonHealthUnknown ReasonCode = "health_unknown"

	// ReasonQuotaNotObserved means the provider carries no quota observation.
	ReasonQuotaNotObserved ReasonCode = "quota_not_observed"
	// ReasonQuotaUnknown means quota could not be established; the snapshot
	// carries the reason.
	ReasonQuotaUnknown ReasonCode = "quota_unknown"
	// ReasonQuotaExhausted means the subscription quota is exhausted.
	ReasonQuotaExhausted ReasonCode = "quota_exhausted"
	// ReasonQuotaReserved means the remaining quota is reserved for another
	// workload.
	ReasonQuotaReserved ReasonCode = "quota_reserved"
	// ReasonQuotaIneligible means the quota state is not an eligible one.
	ReasonQuotaIneligible ReasonCode = "quota_ineligible"
	// ReasonQuotaUnknownOptIn means the selected route's eligibility rests on
	// the operator's explicit opt-in for a provider whose subscription quota is
	// unknown. It is a caveat on the decision: the quota state stays UNKNOWN.
	ReasonQuotaUnknownOptIn ReasonCode = "quota_unknown_opt_in"

	// ReasonProviderCooldown means routing policy cooled the provider down.
	ReasonProviderCooldown ReasonCode = "provider_cooldown"

	// ReasonRequestBudgetExhausted means the local daily request budget is exhausted.
	ReasonRequestBudgetExhausted ReasonCode = "request_budget_exhausted"
	// ReasonRequestBudgetUnverifiable means a configured local daily request
	// budget could not be verified.
	ReasonRequestBudgetUnverifiable ReasonCode = "request_budget_unverifiable"

	// ReasonOverrideTargetUnknown means the manual override named an alias the
	// catalogue does not have.
	ReasonOverrideTargetUnknown ReasonCode = "override_target_unknown"
	// ReasonOverrideProviderMismatch means the manual override named a provider
	// the alias does not belong to.
	ReasonOverrideProviderMismatch ReasonCode = "override_provider_mismatch"
	// ReasonOverrideAffinityConflict means the manual override named another
	// route than the one the session holds a viable lease on.
	ReasonOverrideAffinityConflict ReasonCode = "override_affinity_conflict"
	// ReasonManualModeNoRoute means the controller is in manual mode and the
	// request named no explicit route.
	ReasonManualModeNoRoute ReasonCode = "manual_mode_no_route"
	// ReasonNoEligibleCandidate means no candidate passed the hard constraints.
	ReasonNoEligibleCandidate ReasonCode = "no_eligible_candidate"
)

// NamesOverride says whether the code says that a manual override was
// involved in the decision.
//
// The codes of an override are read from every source a record has: a record
// that says in one of them that the request named its own route is excluded
// from the policy evidence, so the sources may disagree about them without the
// record being damaged.
func (c ReasonCode) NamesOverride() bool {
	switch c {
	case ReasonSelectedByOverride, ReasonNotSelectedByOverride,
		ReasonOverrideTargetUnknown, ReasonOverrideProviderMismatch,
		ReasonOverrideAffinityConflict:
		return true
	}
	return false
}

// Known reports whether the code is one of the documented reason codes.
//
// It is the single place that decides what a code is: the store validates a
// persisted code against it, so routing and storage cannot drift into two
// vocabularies that only look alike.
func (c ReasonCode) Known() bool {
	switch c {
	case ReasonSelectedByPreference, ReasonSelectedByOverride, ReasonSelectedByAffinity,
		ReasonEligibleNotSelected, ReasonNotSelectedByOverride, ReasonNotSelectedByAffinity,
		ReasonModelDisabled, ReasonProviderDisabled, ReasonCapabilityMismatch, ReasonModelUnavailableWindow,
		ReasonEntitlementDenied, ReasonEntitlementUnknown,
		ReasonHealthNotObserved, ReasonHealthStale, ReasonProviderUnavailable, ReasonHealthUnknown,
		ReasonQuotaNotObserved, ReasonQuotaUnknown, ReasonQuotaExhausted, ReasonQuotaReserved,
		ReasonQuotaIneligible, ReasonQuotaUnknownOptIn, ReasonProviderCooldown,
		ReasonRequestBudgetExhausted, ReasonRequestBudgetUnverifiable,
		ReasonOverrideTargetUnknown, ReasonOverrideProviderMismatch,
		ReasonOverrideAffinityConflict, ReasonManualModeNoRoute, ReasonNoEligibleCandidate:
		return true
	}
	return false
}
