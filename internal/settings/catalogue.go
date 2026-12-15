package settings

import "sort"

// Catalogue is the runtime model catalogue and routing policy consumed by the
// routing selector. It contains no loader, environment, or Koanf concerns.
type Catalogue struct {
	ModelAliases map[string]Model
	Routing      Routing
	// Performance is the performance preference policy. It is disabled by
	// default, and then it has no effect on any decision.
	Performance Performance
	// Providers carries the operator's provider enablement. A missing
	// provider means enabled, for backward compatibility.
	Providers map[string]bool
	// ProviderCapabilities carries the capabilities each provider documents.
	// A missing provider has unknown capabilities: nothing is claimed and
	// nothing is denied.
	ProviderCapabilities map[string]ProviderCapabilities
	// Gateway carries what the gateway adapter of each provider can serve.
	// A missing provider has no gateway route, and a provider without a
	// route imposes no gateway constraint on the routing.
	Gateway map[string]GatewayCapabilities
	// Entitlements carries the entitlement of the account of every provider,
	// by the upstream model id. A model nobody declared keeps the unknown
	// entitlement: nobody established it.
	Entitlements map[string]map[string]Entitlement
}

// SortedAliases returns catalogue aliases in a stable order.
func SortedAliases(models map[string]Model) []string {
	aliases := make([]string, 0, len(models))
	for alias := range models {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}

// Candidates returns, sorted, the aliases routing may use for a request with
// these requirements.
//
// Selection is conservative: a capability counts only when the catalogue says
// "supported", so an unverified or unsupported one excludes the model. A
// requirement the catalogue never confirmed is therefore never answered by a
// guess. Disabled entries are never candidates. An empty Requirements matches
// every enabled model.
func (c Catalogue) Candidates(r Requirements) []string {
	aliases := make([]string, 0, len(c.ModelAliases))
	for _, alias := range SortedAliases(c.ModelAliases) {
		if m := c.ModelAliases[alias]; m.IsEnabled() && c.ProviderEnabled(m.Provider()) && r.SatisfiedBy(m) && c.entitlementAllows(m) {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

// entitlementAllows reports whether the entitlement of the account lets the
// model into the routing.
//
// The contract of the entitlement is the one of EntitlementVerdict: an
// entitlement the operator declared is read as it was written, so a granted
// one lets the model into the routing and an explicitly unknown one keeps it
// out. An unknown entitlement is the absence of a confirmation, not a
// permission.
//
// An entitlement nobody declared is a different fact: it is a catalogue that
// predates the entitlement, and it keeps the behaviour of the configurations
// that predate it, so that the absence of the new field does not take a model
// of the operator out of the routing. That is the migration contract of the
// entitlement.
func (c Catalogue) entitlementAllows(m Model) bool {
	id := m.Identity()
	if id.Model == "" {
		return true
	}
	return c.EntitlementVerdict(id.Provider, id.Model).Allows()
}

// Model returns the catalogue entry for an alias.
func (c Catalogue) Model(alias string) (Model, bool) {
	m, ok := c.ModelAliases[alias]
	return m, ok
}

// ProviderEnabled reports whether the provider is enabled. A missing
// provider means enabled.
func (c Catalogue) ProviderEnabled(name string) bool {
	enabled, ok := c.Providers[name]
	if !ok {
		return true
	}
	return enabled
}

// ProviderCapability returns the capabilities the provider documents. A
// provider that is not in the catalogue has unknown capabilities.
func (c Catalogue) ProviderCapability(name string) ProviderCapabilities {
	return c.ProviderCapabilities[name]
}

// GatewayCapability returns what the gateway adapter of the provider can
// carry. A provider without a gateway route has none.
func (c Catalogue) GatewayCapability(name string) GatewayCapabilities {
	return c.Gateway[name]
}

// Entitlement returns the entitlement of the account of the provider for the
// upstream model. A model that was never declared is unknown.
func (c Catalogue) Entitlement(provider, model string) Entitlement {
	return c.EntitlementVerdict(provider, model).State
}

// EntitlementVerdict returns what the catalogue knows about the entitlement
// of the account of the provider for the upstream model: the state of the
// entitlement and whether the operator declared it at all. A model that was
// never declared has no entitlement: the account of the provider was never
// asked about it.
func (c Catalogue) EntitlementVerdict(provider, model string) EntitlementVerdict {
	state, declared := c.Entitlements[provider][model]
	return EntitlementVerdict{State: NormalizeEntitlement(state), Declared: declared}
}
