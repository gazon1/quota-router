package routing

import (
	"fmt"
)

// The manual override is the one way a caller names a route directly. It is
// bounded: it may skip preferences and rankings, never the hard constraints,
// and it never turns a request into a request for automatic routing.

// overrideIdentity validates the provider/alias pair the override names
// against the catalogue.
//
// An alias the catalogue does not have names no route, and an alias that
// belongs to another provider than the one named is a different route than the
// one that was asked for. Both are refused: answering either one with another
// route would be an automatic selection the caller never asked for.
func (s Selector) overrideIdentity(target, provider string) (ReasonCode, string, bool) {
	model, known := s.Catalogue.ModelAliases[target]
	if !known {
		return ReasonOverrideTargetUnknown,
			fmt.Sprintf("manual override rejected: %q is not a configured alias", target),
			false
	}
	if provider != "" && model.Provider() != provider {
		return ReasonOverrideProviderMismatch,
			fmt.Sprintf("manual override rejected: provider %q does not own alias %q, which belongs to provider %q", provider, target, model.Provider()),
			false
	}
	return "", "", true
}

// eliminationOf returns the stable code and the prose of the stage that
// eliminated an alias. It is how a refused override names the constraint that
// made the target ineligible.
func eliminationOf(rejected []RejectedCandidate, alias string) (ReasonCode, string) {
	if r, ok := rejectedCandidate(rejected, alias); ok {
		return r.Code, fmt.Sprintf("manual override rejected: target %q is not eligible: %s", alias, r.Reason)
	}
	return ReasonOverrideTargetUnknown,
		fmt.Sprintf("manual override rejected: target %q is not a candidate", alias)
}

// overrideAffinityConflict reports whether the override names another route
// than the one the session holds a viable lease on.
//
// A lease is viable when its route still passes the hard constraints, and also
// when it was excluded only by a transient observation: in both cases the
// session is on that route, and moving it would rebuild the conversation's
// context in the middle of a turn. The explicit way out is to release the
// session at a safe turn boundary, not a silent re-pin.
//
// A lease whose route was excluded for a durable reason (exhausted quota, an
// unavailable provider, a cooldown) does not conflict: the session has to move
// anyway, so the override decides where it goes.
func overrideAffinityConflict(affinityCandidate candidate, applies bool, target string, candidates []candidate, rejected []RejectedCandidate) (ReasonCode, string, bool) {
	if !applies || affinityCandidate.Alias == target {
		return "", "", true
	}
	viable := containsAlias(candidates, affinityCandidate.Alias)
	if !viable {
		held, _ := heldThroughTransient(rejected, affinityCandidate.Alias)
		viable = held
	}
	if !viable {
		return "", "", true
	}
	return ReasonOverrideAffinityConflict,
		fmt.Sprintf("manual override rejected: it names %q but the session holds a viable lease on %q; release the session at a safe turn boundary to migrate it",
			target, affinityCandidate.Alias),
		false
}

// rejectOverride records a refused manual override.
//
// The request is refused, not answered differently: the decision carries no
// selected route, the stable code of the cause, and the prose beside it. The
// caller's own words (the alias it named) are part of the reason, because the
// reason is about the request the caller made.
func (d *Decision) rejectOverride(code ReasonCode, reason, target, provider string) {
	d.OverrideRejected = true
	d.OverrideReasonCode = code
	d.OverrideReason = reason
	d.NoRouteReasonCode = code
	d.NoRouteReason = reason
	d.Reasons = append(d.Reasons, reason)
	if target != "" {
		d.Rejected = append(d.Rejected, RejectedCandidate{
			Alias:    target,
			Provider: provider,
			Stage:    "manual_override",
			Code:     code,
			Reason:   reason,
		})
	}
}
