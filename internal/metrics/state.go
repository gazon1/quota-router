package metrics

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gazon1/quota-router/internal/application"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/store"
)

// stateCollector publishes the state gauges: what the persisted poll cycles
// say about every provider's subscription quota and health.
//
// It is separate from the event counters because the two have different
// lifetimes. A counter is written when an event happens; a state gauge is
// rebuilt from what the store holds at scrape time. Keeping them apart makes
// the concurrency rule of each explicit: the counters are safe as they are,
// while the gauges are published under one lock, so a scrape reads one
// consistent state instead of a half-rebuilt one.
type stateCollector struct {
	// mu serializes the refreshes and the expositions they are read in.
	mu    sync.Mutex
	cfg   config.Config
	vocab vocab
	state StateReader

	quotaState     *prometheus.GaugeVec // provider, source, state
	quotaReason    *prometheus.GaugeVec // provider, reason
	quotaRemaining *prometheus.GaugeVec // provider, window
	quotaLimit     *prometheus.GaugeVec // provider, window
	quotaAge       *prometheus.GaugeVec // provider
	healthState    *prometheus.GaugeVec // provider, state
	healthReason   *prometheus.GaugeVec // provider, reason
	healthAge      *prometheus.GaugeVec // provider
	cooldown       *prometheus.GaugeVec // provider
	stateErrors    prometheus.Counter
}

// newStateCollector builds the state gauges of one controller. The state
// reader may be nil: the gauges then stay empty, and the event counters still
// work.
func newStateCollector(cfg config.Config, v vocab, state StateReader) *stateCollector {
	return &stateCollector{
		cfg:   cfg,
		vocab: v,
		state: state,

		quotaState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_quota_state",
			Help:      "Subscription quota state of a provider, one series per state (1 for the current state, 0 otherwise).",
		}, []string{"provider", "source", "state"}),
		quotaReason: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_quota_unknown_reason",
			Help:      "Why a provider's subscription quota is UNKNOWN, one series per reason.",
		}, []string{"provider", "reason"}),
		quotaRemaining: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_quota_remaining",
			Help:      "Remaining subscription quota of a provider window, in the provider's own unit. Absent for an UNKNOWN provider.",
		}, []string{"provider", "window"}),
		quotaLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_quota_limit",
			Help:      "Granted subscription quota of a provider window, in the provider's own unit. Absent for an UNKNOWN provider.",
		}, []string{"provider", "window"}),
		quotaAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_quota_snapshot_age_seconds",
			Help:      "Age of the quota observation a provider's state was derived from.",
		}, []string{"provider"}),
		healthState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_health_state",
			Help:      "Provider health state, one series per state (1 for the current state, 0 otherwise).",
		}, []string{"provider", "state"}),
		healthReason: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_health_reason",
			Help:      "Why a provider's health is what it is, one series per reason.",
		}, []string{"provider", "reason"}),
		healthAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_health_age_seconds",
			Help:      "Age of the health observation a provider's state was derived from.",
		}, []string{"provider"}),
		cooldown: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "provider_cooldown_active",
			Help:      "1 while a provider is excluded from routing by a cooldown.",
		}, []string{"provider"}),
		stateErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "state_collection_errors_total",
			Help:      "Scrapes that could not read the persisted poll state.",
		}),
	}
}

// collectors are the collectors this publisher owns, so the registry takes
// them all at once.
func (c *stateCollector) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		c.quotaState, c.quotaReason, c.quotaRemaining, c.quotaLimit, c.quotaAge,
		c.healthState, c.healthReason, c.healthAge, c.cooldown, c.stateErrors,
	}
}

// serve refreshes the state gauges and serves the exposition, holding the
// lock across both: a concurrent scrape waits for the refresh to finish
// instead of reading a half-published state.
func (c *stateCollector) serve(ctx context.Context, w http.ResponseWriter, r *http.Request, h http.Handler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publish(ctx)
	h.ServeHTTP(w, r)
}

// publish rebuilds the state gauges from the persisted poll cycles.
//
// The read comes first: a failed read keeps the last published state, so a
// temporary database error does not look like "no provider was ever
// observed". The gauges are reset only once the new state is in hand, so a
// provider that disappeared leaves no stale series behind.
func (c *stateCollector) publish(ctx context.Context) {
	if c.state == nil {
		return
	}
	cycles, err := c.state.PollCycles(ctx)
	if err != nil {
		c.stateErrors.Inc()
		return
	}
	c.reset()
	now := time.Now().UTC()
	bound := c.staleAfter()
	for provider, cycle := range cycles {
		c.quotaProvider(provider, cycle, now, bound)
		c.healthProvider(provider, cycle, now, bound)
	}
}

// reset drops the published state, so the next publication describes the
// providers that exist now and not the ones that are gone.
func (c *stateCollector) reset() {
	c.quotaState.Reset()
	c.quotaReason.Reset()
	c.quotaRemaining.Reset()
	c.quotaLimit.Reset()
	c.quotaAge.Reset()
	c.healthState.Reset()
	c.healthReason.Reset()
	c.healthAge.Reset()
	c.cooldown.Reset()
}

// quotaProvider publishes the subscription quota of one provider. The state is
// the actionable one — the same judgement the selector and the status endpoint
// make — so a stale or unusable observation reads as UNKNOWN, never as zero
// remaining.
func (c *stateCollector) quotaProvider(provider string, cycle store.PollCycle, now time.Time, bound time.Duration) {
	p := c.vocab.providerLabel(provider)
	snap := application.QuotaAt(cycle.Snapshot, cycle.AttemptAt, now, bound, c.cfg.Routing.LowQuotaThreshold)
	state, reason := snap.StateAt(now, bound)

	c.quotaState.WithLabelValues(p, sourceLabel(snap.Source), quotaStateLabel(state)).Set(1)
	// The age of the observation is published before the unknown case: an
	// unusable quota still has an age, and a monitoring system must be able to
	// tell a slightly stale observation from one that is hours old.
	if age, ok := observationAge(snap.ObservedAt, now); ok {
		c.quotaAge.WithLabelValues(p).Set(age)
	}
	if state == quota.QuotaUnknown {
		// An unknown quota has no usable number to report, and the reason is
		// the whole content of the observation.
		c.quotaReason.WithLabelValues(p, quotaReasonLabel(reason)).Set(1)
		return
	}
	for _, w := range snap.Windows {
		win := windowLabel(w.Name)
		if w.Remaining != nil {
			c.quotaRemaining.WithLabelValues(p, win).Set(*w.Remaining)
		}
		if w.Limit != nil {
			c.quotaLimit.WithLabelValues(p, win).Set(*w.Limit)
		}
	}
}

// healthProvider publishes the health of one provider, under the same
// freshness rule as the quota: an observation that is not actionable reads as
// UNKNOWN, so the endpoint cannot report a provider healthy that nothing has
// heard from lately.
func (c *stateCollector) healthProvider(provider string, cycle store.PollCycle, now time.Time, bound time.Duration) {
	p := c.vocab.providerLabel(provider)
	state := application.ProviderStateFromStore(cycle.Health)
	health := state.Health
	if quota.ClassifyHealth(state.ObservedAt, now, bound) != quota.HealthFresh {
		health = quota.HealthUnknown
	}
	c.healthState.WithLabelValues(p, healthStateLabel(health)).Set(1)
	if r := state.Reason(); r != "" {
		c.healthReason.WithLabelValues(p, healthReasonLabel(r)).Set(1)
	}
	// The age is published only for an observation that has one: a future
	// timestamp is not an age of minus two hours, it is an observation that
	// cannot be believed.
	if age, ok := observationAge(state.ObservedAt, now); ok {
		c.healthAge.WithLabelValues(p).Set(age)
	}
	cooldown := 0.0
	if state.CooldownActive(now) {
		cooldown = 1
	}
	c.cooldown.WithLabelValues(p).Set(cooldown)
}

// observationAge is the age of an observation in seconds.
//
// A zero timestamp was never observed and a future-dated one cannot be
// believed: neither has an age to report, and a negative age would be invalid
// operational information. The series is left out instead, so a monitoring
// system reads the absence rather than a number it cannot interpret.
func observationAge(observedAt, now time.Time) (float64, bool) {
	if observedAt.IsZero() || observedAt.After(now) {
		return 0, false
	}
	return now.Sub(observedAt).Seconds(), true
}

// staleAfter is the freshness bound of an observation: three polling
// intervals, the same bound the selector and the status endpoint apply.
func (c *stateCollector) staleAfter() time.Duration {
	interval := c.cfg.Polling.Interval
	if interval <= 0 {
		return 90 * time.Second
	}
	return 3 * interval
}
