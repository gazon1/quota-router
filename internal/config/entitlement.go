package config

import "github.com/gazon1/quota-router/internal/settings"

// Entitlement is the permission of the account of a provider for one model.
//
// It is a fact about the account, and it is represented apart from the
// observed presence of the model and from the operator's enablement of it:
// a model the provider lists is not thereby usable by the account, and a
// model the operator enabled is not thereby permitted.
//
// The unknown state is the honest one. It is written "unknown" or left
// out, and it never grants anything: an unknown entitlement can only leave
// the decision to the other checks.
type Entitlement string

// runtime converts the declared entitlement to the runtime shape.
func (e Entitlement) runtime() settings.Entitlement {
	switch settings.NormalizeEntitlement(settings.Entitlement(e)) {
	case settings.EntitlementGranted:
		return settings.EntitlementGranted
	case settings.EntitlementDenied:
		return settings.EntitlementDenied
	default:
		return settings.EntitlementUnknown
	}
}
