package config

import (
	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/settings"
)

// RuntimeCatalogue returns the runtime catalogue view of this config: the configured
// entries and policy converted to the tag-free types routing consumes. It is
// the single conversion point, so nothing downstream reads a koanf tag.
//
// The view shares the config's immutable values — the Enabled pointer, Tasks
// and Days slices, and Models maps are not copied. That is deliberate: the
// loader runs once at startup and the result is never mutated afterwards, so a
// deep copy would buy nothing and cost allocations on every call. Treat both
// Config and its Catalogue as read-only once Load returns.
func (c Config) RuntimeCatalogue() settings.Catalogue {
	models := make(map[string]settings.Model, len(c.Catalogue.Aliases))
	providers := make(map[string]bool, len(c.Providers))
	providerCapabilities := make(map[string]settings.ProviderCapabilities, len(c.Providers))
	gateway := make(map[string]settings.GatewayCapabilities, len(c.Providers))
	entitlements := make(map[string]map[string]settings.Entitlement, len(c.Providers))
	for id, p := range c.Providers {
		providers[id] = p.IsEnabled()
		providerCapabilities[id] = p.Capabilities.runtime()
		gateway[id] = p.Gateway.runtime()
		if len(p.Entitlement) > 0 {
			granted := make(map[string]settings.Entitlement, len(p.Entitlement))
			for model, entitlement := range p.Entitlement {
				granted[model] = entitlement.runtime()
			}
			entitlements[id] = granted
		}
	}
	for alias, m := range c.Catalogue.Aliases {
		models[alias] = m.runtime()
	}
	return settings.Catalogue{
		ModelAliases:         models,
		Routing:              c.Routing.runtime(),
		Performance:          c.Performance.runtime(),
		Providers:            providers,
		ProviderCapabilities: providerCapabilities,
		Gateway:              gateway,
		Entitlements:         entitlements,
	}
}

// BudgetPolicy returns the runtime budget policy of the configuration: the
// daily caps of the canonical providers and models, and the zone the budget
// period runs in. A cap that is not configured is absent from the policy,
// which is unlimited; a cap of zero is present and denies every request.
func (c Config) BudgetPolicy() budget.Policy {
	policy := budget.Policy{
		Timezone:  c.Budgets.Timezone,
		Providers: map[string]int{},
		Models:    map[string]int{},
	}
	for provider, b := range c.Budgets.Providers {
		if b.DailyRequests != nil {
			policy.Providers[provider] = *b.DailyRequests
		}
	}
	for key, b := range c.Budgets.Models {
		if b.DailyRequests != nil {
			policy.Models[key] = *b.DailyRequests
		}
	}
	return policy
}
