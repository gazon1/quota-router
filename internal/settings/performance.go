package settings

import (
	"time"

	"github.com/gazon1/quota-router/internal/performance"
)

// Performance configures the performance preference of the routing policy
// (issue #25).
//
// Performance is a soft preference. It may break a tie among candidates the
// configured preference does not distinguish, and it may never override a hard
// constraint, a viable session affinity, or an explicit provider/model
// priority.
//
// The switch is explicit and off by default: a deployment that never mentions
// performance behaves exactly as it did before.
type Performance struct {
	// Enabled turns the performance preference on.
	Enabled bool
	// Metric is the measurement the comparison uses. Total latency and time to
	// first token are different measurements and are never compared with each
	// other.
	Metric performance.Metric
	// Window is the observation window the summaries cover. Two candidates are
	// only compared when their summaries cover the same window.
	Window time.Duration
	// MinSamples is the minimum number of samples a summary needs before it may
	// influence a decision.
	MinSamples int
	// MaxAge bounds how old the newest observation of a summary may be.
	MaxAge time.Duration
	// MinImprovementMS is the absolute improvement, in milliseconds, a
	// challenger needs over the current route. Zero disables this threshold.
	MinImprovementMS float64
	// MinImprovementRatio is the relative improvement a challenger needs over
	// the current route. Zero disables this threshold.
	MinImprovementRatio float64
	// SustainedWindow is how long a challenger must have been measurably
	// better before it may displace the current route.
	SustainedWindow time.Duration
	// Cooldown is how long a session may not switch because of performance
	// after it did. Zero disables the cooldown.
	Cooldown time.Duration
}
