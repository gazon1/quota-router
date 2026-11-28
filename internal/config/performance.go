package config

import (
	"time"

	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/settings"
)

// Performance configures the performance preference of the routing policy
// (issue #25).
//
// Performance is a soft preference only. It may break a tie among candidates
// the configured preference does not distinguish; it may never override a hard
// constraint, a viable session affinity, or an explicit provider/model
// priority.
//
// The switch is explicit and off by default: a deployment that never mentions
// performance behaves exactly as it did before.
type Performance struct {
	// Enabled turns the performance preference on.
	Enabled bool `koanf:"enabled"`
	// Metric is the measurement the comparison uses: "total_latency" or
	// "ttft". The two are different measurements and are never mixed.
	Metric string `koanf:"metric" validate:"oneof=total_latency ttft"`
	// Window is the observation window the summaries cover, for example "24h".
	// Two candidates are only compared when their summaries cover the same
	// window.
	Window time.Duration `koanf:"window" validate:"gt=0"`
	// MinSamples is the minimum number of samples a summary needs before it
	// may influence a decision. Below it the summary is UNKNOWN, not zero.
	MinSamples int `koanf:"min_samples" validate:"gte=0"`
	// MaxAge bounds how old the newest observation of a summary may be, for
	// example "2h". An older summary is stale and is not acted on.
	MaxAge time.Duration `koanf:"max_age" validate:"gt=0"`
	// MinImprovementMS is the absolute improvement in milliseconds a
	// challenger needs over the current route before it may displace it.
	// Zero disables this threshold.
	MinImprovementMS float64 `koanf:"min_improvement_ms" validate:"gte=0"`
	// MinImprovementRatio is the relative improvement a challenger needs over
	// the current route, as a fraction of the current route's value. Zero
	// disables this threshold.
	MinImprovementRatio float64 `koanf:"min_improvement_ratio" validate:"gte=0,lte=1"`
	// SustainedWindow is how long a challenger must have been measurably
	// better before it may displace the current route, for example "15m".
	SustainedWindow time.Duration `koanf:"sustained_window" validate:"gt=0"`
	// Cooldown is how long a session may not switch because of performance
	// after it switched, for example "30m". Zero disables the cooldown.
	Cooldown time.Duration `koanf:"cooldown" validate:"gte=0"`
}

// runtime converts the policy to the runtime shape the selector reads.
func (p Performance) runtime() settings.Performance {
	return settings.Performance{
		Enabled:             p.Enabled,
		Metric:              performance.Metric(p.Metric),
		Window:              p.Window,
		MinSamples:          p.MinSamples,
		MaxAge:              p.MaxAge,
		MinImprovementMS:    p.MinImprovementMS,
		MinImprovementRatio: p.MinImprovementRatio,
		SustainedWindow:     p.SustainedWindow,
		Cooldown:            p.Cooldown,
	}
}
