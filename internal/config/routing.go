package config

import "github.com/gazon1/quota-router/internal/settings"

// Routing and ProviderRouting are the configuration shape of the routing
// policy. The runtime shape lives in internal/settings, stripped of koanf tags
// and validation rules; Catalogue converts one to the other.

// Routing configures routing thresholds, the routing mode and the static
// provider/model preference order.
type Routing struct {
	// Mode is the routing mode the controller runs in. It is one setting, not a
	// set of booleans: manual (the default) makes no policy-driven automatic
	// selection, shadow keeps the live route and evaluates the policy on a
	// branch, active makes the policy decision the route.
	//
	// The default is manual on purpose: a fresh installation and an upgraded
	// one stay non-active until an operator names a mode. An unknown mode is a
	// startup error, never a silent fallback.
	Mode settings.RoutingMode `koanf:"mode" validate:"oneof=manual shadow active"`
	// LowQuotaThreshold is the remaining-quota fraction at or below which a
	// provider counts as scarce and loses to a healthier candidate.
	LowQuotaThreshold float64 `koanf:"low_quota_threshold" validate:"gt=0,lte=1"`
	// ReserveFraction is the remaining-quota fraction reserved for reasoning and
	// coding workloads. Zero disables the reserve.
	ReserveFraction float64 `koanf:"reserve_fraction" validate:"gte=0,lte=1"`
	// Providers is the static preference order, keyed by provider name.
	Providers map[string]ProviderRouting `koanf:"providers" validate:"dive,keys,required,endkeys,required"`
	// UnknownQuotaOptIn names the providers, or the single provider/model ids,
	// whose subscription quota is genuinely unknown and that the operator
	// accepts anyway.
	//
	// An entry is a provider name ("commandcode") or one model id
	// ("commandcode/stealth/glyph-cluster:free"). The list is empty by default:
	// an unknown quota is then ineligible, which is the conservative policy.
	// An opt-in never turns an unknown quota into an available one — the quota
	// state stays UNKNOWN in every snapshot, decision and status — and it
	// relaxes the quota stage only: disabled models, missing capabilities,
	// unhealthy providers, cooldowns and unavailable windows still exclude a
	// candidate.
	//
	// File-configured (a comma-separated environment value names one entry per
	// comma); the operator accepts unknown subscription limits when they set it.
	UnknownQuotaOptIn []string `koanf:"unknown_quota_opt_in" validate:"dive,required"`
}

// ProviderRouting orders one provider and the model aliases served by it.
type ProviderRouting struct {
	// Priority is this provider's static preference rank; lower is preferred.
	Priority int `koanf:"priority" validate:"gt=0"`
	// Models orders catalogue aliases within this provider; lower is preferred.
	Models map[string]int `koanf:"models" validate:"dive,keys,required,endkeys,gt=0"`
}

// runtime converts the policy to the runtime shape the selector reads.
func (r Routing) runtime() settings.Routing {
	out := settings.Routing{
		LowQuotaThreshold: r.LowQuotaThreshold,
		ReserveFraction:   r.ReserveFraction,
		Providers:         make(map[string]settings.ProviderRouting, len(r.Providers)),
		UnknownQuotaOptIn: append([]string(nil), r.UnknownQuotaOptIn...),
	}
	for name, p := range r.Providers {
		out.Providers[name] = settings.ProviderRouting{Priority: p.Priority, Models: p.Models}
	}
	return out
}
