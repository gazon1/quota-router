package settings

// ProviderCapabilities are the capabilities of a provider as a whole: what the
// provider itself documents, as opposed to what one of its models supports.
//
// The two capabilities are independent and neither is inferred from the
// other. A provider can document a model listing without documenting a
// quota API, and a quota API without a listing: a provider that exposes a
// model-list endpoint does not prove that it exposes quota information.
//
// The capabilities are descriptive metadata. They are not operator
// enablement, not entitlement, not quota and not routing authorization: a
// provider whose capabilities are unknown is not a provider without
// capabilities, and a provider whose capabilities say "supported" has not
// been given anything.
type ProviderCapabilities struct {
	// ModelDiscovery reports whether the provider documents a model listing.
	ModelDiscovery Capability
	// QuotaAPI reports whether the provider documents a subscription quota
	// API.
	QuotaAPI Capability
}

// SupportsModelDiscovery reports whether the provider is known to document a
// model listing. Unknown is not supported: only an explicit "supported"
// answers yes, and a discovery that succeeded never proves that the next one
// will.
func (p ProviderCapabilities) SupportsModelDiscovery() bool {
	return p.ModelDiscovery.Supported()
}

// SupportsQuotaAPI reports whether the provider is known to document a
// subscription quota API. Unknown is not supported: an unverified surface is
// never read as a quota source.
func (p ProviderCapabilities) SupportsQuotaAPI() bool {
	return p.QuotaAPI.Supported()
}

// GatewayCapabilities is what a gateway adapter can carry for a provider:
// the requests its route serves.
//
// It is a property of the adapter, not of the upstream model. An adapter
// that translates or emulates a transport does not make the upstream support
// the request natively, so the two are read apart and never as one.
type GatewayCapabilities struct {
	// AllowedRequests names the requests the route serves. A request that is
	// not named is refused.
	AllowedRequests map[string]bool
}

// Carries reports whether the adapter carries the named request.
func (g GatewayCapabilities) Carries(request string) bool {
	return g.AllowedRequests[request]
}
