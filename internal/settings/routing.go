package settings

// RoutingMode is the effective routing mode of the controller. It is one
// setting, not a set of booleans: the mode says what the controller is allowed
// to decide, and every other behaviour follows from it.
//
// The vocabulary is closed. An unknown mode is a configuration error, never a
// silent fallback to a mode nobody asked for.
type RoutingMode string

const (
	// RoutingModeManual is the safe default: the controller makes no
	// policy-driven automatic selection. A route comes only from an explicit
	// request override; without one the request is answered with the explicit
	// no-route result.
	RoutingModeManual RoutingMode = "manual"
	// RoutingModeShadow keeps the live route the policy decision and evaluates
	// the policy on a branch of its own, recording the hypothetical selection
	// beside it. The evaluation never changes the live alias.
	//
	// This is the behaviour the controller had before the mode existed: it
	// answered every request with the policy decision and recorded a second
	// evaluation of the same policy beside it. The mode keeps that behaviour and
	// replaces the old shadow.enabled switch with the mode itself.
	RoutingModeShadow RoutingMode = "shadow"
	// RoutingModeActive makes the policy decision the route the agent is told
	// to use.
	RoutingModeActive RoutingMode = "active"
)

// Known reports whether the mode is one of the documented modes. It is the one
// place that decides what a mode is, so the configuration validation and the
// runtime cannot drift into two vocabularies.
func (m RoutingMode) Known() bool {
	switch m {
	case RoutingModeManual, RoutingModeShadow, RoutingModeActive:
		return true
	}
	return false
}

// OrDefault returns the mode, treating an unset value as manual. A
// configuration that never named a mode must never route automatically, so an
// empty mode fails to the safe one instead of to the last one used.
func (m RoutingMode) OrDefault() RoutingMode {
	if m == "" {
		return RoutingModeManual
	}
	return m
}

// Routing configures routing thresholds and the static provider/model
// preference order. Preference is consulted only after hard constraints and
// viable session affinity.
type Routing struct {
	// LowQuotaThreshold is the remaining-quota fraction at or below which a
	// provider counts as scarce and loses to a healthier candidate.
	LowQuotaThreshold float64
	// ReserveFraction is the remaining-quota fraction reserved for reasoning and
	// coding workloads. A provider at or below this fraction is ineligible for
	// those task classes while quota is not exhausted. Zero disables the reserve.
	ReserveFraction float64
	// Providers is the static preference order. Keys are provider names as they
	// appear in model ids (<provider>/<model>). When empty, no static preference
	// is configured.
	Providers map[string]ProviderRouting
	// UnknownQuotaOptIn names the providers, or the single provider/model ids,
	// whose subscription quota is genuinely unknown and that the operator
	// accepts anyway.
	//
	// An entry is a provider name ("commandcode") or one model id
	// ("commandcode/stealth/glyph-cluster:free"). The list is empty by default:
	// an unknown quota is then ineligible, which is the conservative policy.
	UnknownQuotaOptIn []string
}

// AllowsUnknownQuota reports whether the operator explicitly opted this
// provider or this model in to routing while its subscription quota is unknown.
//
// The opt-in relaxes the quota stage only. It never makes a disabled model,
// a missing capability, an unhealthy provider, a cooldown or an unavailable
// window eligible, and it never turns an unknown quota into an available one:
// the quota state stays UNKNOWN and is reported as such.
func (r Routing) AllowsUnknownQuota(provider, model string) bool {
	for _, entry := range r.UnknownQuotaOptIn {
		if entry == provider || entry == model {
			return true
		}
	}
	return false
}

// ProviderRouting orders one provider and the model aliases served by it.
// Lower numeric priority means higher preference.
type ProviderRouting struct {
	// Priority is this provider's static preference rank. Lower values are
	// preferred.
	Priority int
	// Models orders catalogue aliases within this provider. Model priority is
	// scoped to this provider and never compared across providers.
	Models map[string]int
}
