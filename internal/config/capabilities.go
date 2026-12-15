package config

import "github.com/gazon1/quota-router/internal/settings"

// ProviderCapabilities are the capabilities a provider itself documents, as
// opposed to the capabilities of one of its models.
//
// The two fields are independent and neither is inferred from the other: a
// provider may document a model listing without documenting a quota API, and
// a quota API without a listing. A model discovery that succeeded never
// proves that the provider has a quota API, and a quota API never proves that
// the provider lists its models.
//
// The capabilities are descriptive metadata. They are not operator
// enablement, not entitlement, not quota and not routing authorization.
type ProviderCapabilities struct {
	// ModelDiscovery reports whether the provider documents a model listing.
	// Absent means unverified: nobody established it either way.
	ModelDiscovery Capability `koanf:"model_discovery" validate:"omitempty,oneof=unknown supported unsupported"`
	// QuotaAPI reports whether the provider documents a subscription quota
	// API. Absent means unverified.
	QuotaAPI Capability `koanf:"quota_api" validate:"omitempty,oneof=unknown supported unsupported"`
}

// runtime converts the declared capabilities to the runtime shape.
func (p ProviderCapabilities) runtime() settings.ProviderCapabilities {
	return settings.ProviderCapabilities{
		ModelDiscovery: settings.NormalizeCapability(p.ModelDiscovery),
		QuotaAPI:       settings.NormalizeCapability(p.QuotaAPI),
	}
}

// DeclaredModelDiscovery returns what the provider declares about its model
// listing. The configured spelling of the unknown state is mapped onto the
// runtime one, so every consumer reads one state.
func (p Provider) DeclaredModelDiscovery() settings.Capability {
	return settings.NormalizeCapability(p.Capabilities.ModelDiscovery)
}

// DeclaredQuotaAPI returns what the provider declares about its subscription
// quota API.
func (p Provider) DeclaredQuotaAPI() settings.Capability {
	return settings.NormalizeCapability(p.Capabilities.QuotaAPI)
}
