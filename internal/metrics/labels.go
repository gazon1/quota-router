package metrics

import (
	"strings"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/store"
)

// Label values are drawn from closed vocabularies. A value outside the
// vocabulary is reduced to "other" (or "none" where the absence is the
// meaning), so a scrape can never grow a new series per request, per session
// or per error message.
const (
	// otherLabel stands for a value outside the vocabulary.
	otherLabel = "other"
	// noneLabel stands for a value that was not reported.
	noneLabel = "none"
	// maxLabelLength bounds the few labels that carry a free-form but
	// configuration-owned name, such as a quota window name.
	maxLabelLength = 64
)

// vocab is the bounded label vocabulary of one controller: the names the
// configuration knows. Both the event counters and the state gauges label
// with it, so a provider is spelled the same way everywhere.
type vocab struct {
	providers map[string]bool
	aliases   map[string]bool
}

// newVocab is the vocabulary of one configuration.
func newVocab(cfg config.Config) vocab {
	return vocab{
		providers: configuredProviders(cfg),
		aliases:   configuredAliases(cfg),
	}
}

// providerLabel is the provider of a metric. Only a configured provider name
// is published: anything else — a typo, a caller-supplied name, a credential
// — becomes "other".
func (v vocab) providerLabel(provider string) string {
	provider = strings.TrimSpace(provider)
	if v.providers[provider] {
		return provider
	}
	if provider == "" {
		return noneLabel
	}
	return otherLabel
}

// aliasLabel is the configured model alias of a metric. An alias nobody
// configured becomes "other".
func (v vocab) aliasLabel(alias string) string {
	alias = strings.TrimSpace(alias)
	if v.aliases[alias] {
		return alias
	}
	if alias == "" {
		return noneLabel
	}
	return otherLabel
}

// sourceLabel is the documented quota source of a provider. It comes from the
// adapter, not from a request, but it is still bounded: a value that is not a
// short token becomes "other".
func sourceLabel(source string) string {
	return tokenLabel(source)
}

// windowLabel is the name of a provider quota window. Same rule as the
// source: a short token or nothing.
func windowLabel(window string) string {
	return tokenLabel(window)
}

// tokenLabel keeps a short, token-shaped value and reduces everything else.
func tokenLabel(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return noneLabel
	}
	if len(value) > maxLabelLength {
		return otherLabel
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_', r == '-', r == '.':
		default:
			return otherLabel
		}
	}
	return value
}

// taskClassLabel is the task class of a routing request. The vocabulary is
// closed: three classes, an absent class, and everything else.
func taskClassLabel(taskClass string) string {
	switch taskClass {
	case "":
		return noneLabel
	case "routine", "coding", "reasoning":
		return taskClass
	}
	return otherLabel
}

// outcomeLabel is the outcome of a routing decision or of a usage report.
func outcomeLabel(outcome string) string {
	switch outcome {
	case "":
		return noneLabel
	case "selected", "no_route", "error":
		return outcome
	case string(store.OutcomeSuccess),
		string(store.OutcomeFailedBeforeFirstToken),
		string(store.OutcomePartialStream),
		string(store.OutcomeCancelled),
		string(store.OutcomeAmbiguous),
		string(store.OutcomeUnknown):
		return outcome
	}
	return otherLabel
}

// errorClassLabel is the closed set of error classes a report may carry.
func errorClassLabel(class string) string {
	switch class {
	case "":
		return noneLabel
	case string(store.ErrorTimeout),
		string(store.ErrorRateLimited),
		string(store.ErrorAuth),
		string(store.ErrorInvalidRequest),
		string(store.ErrorProvider),
		string(store.ErrorNetwork),
		string(store.ErrorUnknown):
		return class
	}
	return otherLabel
}

// quotaStateLabel is the derived subscription quota state.
func quotaStateLabel(state quota.QuotaState) string {
	switch state {
	case quota.Available, quota.LowQuota, quota.Exhausted, quota.QuotaUnknown:
		return string(state)
	}
	return otherLabel
}

// quotaReasonLabel is why a quota is UNKNOWN.
func quotaReasonLabel(reason quota.UnknownReason) string {
	switch reason {
	case quota.UnsupportedNoQuotaAPI:
		return "unsupported"
	case quota.TransientFetchFailure:
		return "fetch_failed"
	case quota.StaleObservation:
		return "stale"
	case quota.MalformedResponse:
		return "malformed"
	case quota.AuthFailure:
		return "auth"
	case quota.NotYetObserved:
		return "not_observed"
	}
	return otherLabel
}

// healthStateLabel is the provider health state.
func healthStateLabel(state quota.Health) string {
	switch state {
	case quota.Healthy, quota.Degraded, quota.Unavailable, quota.HealthUnknown:
		return string(state)
	}
	return otherLabel
}

// healthReasonLabel is why a provider's health is what it is.
func healthReasonLabel(reason quota.HealthReason) string {
	switch reason {
	case quota.ReasonAuthFailed:
		return "auth"
	case quota.ReasonTimeout:
		return "timeout"
	case quota.ReasonRateLimited:
		return "rate_limited"
	case quota.ReasonServerError:
		return "provider_error"
	case quota.ReasonUnreachable:
		return "network"
	case quota.ReasonNotProbed:
		return "not_probed"
	}
	return otherLabel
}

// configuredProviders is the set of provider names the configuration knows:
// the quota providers, the routing providers and the providers of the
// catalogue aliases. A provider label outside this set is "other".
func configuredProviders(cfg config.Config) map[string]bool {
	out := map[string]bool{}
	for name := range cfg.Providers {
		out[name] = true
	}
	for name := range cfg.Routing.Providers {
		out[name] = true
	}
	for _, m := range cfg.RuntimeCatalogue().ModelAliases {
		if p := m.Provider(); p != "" {
			out[p] = true
		}
	}
	return out
}

// configuredAliases is the set of catalogue aliases a label may carry.
func configuredAliases(cfg config.Config) map[string]bool {
	out := map[string]bool{}
	for alias := range cfg.Catalogue.Aliases {
		out[alias] = true
	}
	for alias := range cfg.RuntimeCatalogue().ModelAliases {
		out[alias] = true
	}
	return out
}

// pollErrorClass is the class of a failed poll attempt. Both reasons the poll
// carries are closed vocabularies, so the class is one of a fixed set.
//
// The polling vocabulary is its own: a failed poll says why the quota could
// not be established (unsupported, fetch_failed, stale, malformed,
// not_observed) and, when the health probe is what failed, why the provider
// did not answer. Collapsing both into one shared vocabulary would throw
// away the diagnostic difference between "this provider has no quota API" and
// "this provider timed out".
func pollErrorClass(quotaReason, healthReason string) string {
	switch healthReason {
	case string(quota.ReasonAuthFailed):
		return "auth"
	case string(quota.ReasonTimeout):
		return "timeout"
	case string(quota.ReasonRateLimited):
		return "rate_limited"
	case string(quota.ReasonServerError):
		return "provider_error"
	case string(quota.ReasonUnreachable):
		return "network"
	case string(quota.ReasonNotProbed):
		return "not_probed"
	}
	switch quotaReason {
	case "unsupported":
		return "unsupported"
	case "fetch_failed":
		return "fetch_failed"
	case "stale":
		return "stale"
	case "malformed":
		return "malformed"
	case "auth":
		return "auth"
	case "not_observed":
		return "not_observed"
	}
	return otherLabel
}
