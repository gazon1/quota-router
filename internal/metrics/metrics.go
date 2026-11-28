// Package metrics exposes the controller's operational state as Prometheus
// metrics.
//
// Three signals stay separate here, as they do everywhere else in this
// repository: subscription quota (what the provider reports is left of a
// subscription), provider health (whether the provider answers) and local usage
// (what this installation counted of its own requests). The metric name says
// which is which, so a locally counted token can never be read as provider
// subscription quota.
//
// The label vocabulary is bounded on purpose: provider, configured model alias,
// task class, outcome, error class, quota state, health state and window name.
// Anything outside a bounded vocabulary — a session id, a request id, an API
// key, an arbitrary error message — is reduced to "other" instead of becoming
// a label, so a scrape cannot grow without limit.
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/gazon1/quota-router/internal/application"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/store"
)

// namespace prefixes every metric this package exposes.
const namespace = "quota_router"

// StateReader reads the latest poll cycle per provider: the snapshot, the
// health observation and the freshness anchor, read as one unit.
type StateReader interface {
	PollCycles(ctx context.Context) (map[string]store.PollCycle, error)
}

// Metrics is the registry plus the collectors and counters behind it. It
// implements the observer interfaces of the packages that produce events
// (poll, application) and the usage observer of the server.
type Metrics struct {
	reg   *prometheus.Registry
	cfg   config.Config
	state StateReader

	// providers and aliases are the configured names a label may carry.
	// Everything outside them is reduced to "other".
	providers map[string]bool
	aliases   map[string]bool

	// State gauges. They are refreshed on every scrape from the persisted
	// poll cycles, so they describe the same observation the status endpoint
	// reads and cannot drift from it.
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
	migrations     prometheus.Gauge

	// Event counters.
	pollAttempts *prometheus.CounterVec
	pollErrors   *prometheus.CounterVec
	pollDuration *prometheus.HistogramVec

	routeDecisions *prometheus.CounterVec
	routeSwitches  *prometheus.CounterVec
	routeDuration  *prometheus.HistogramVec

	usageReports *prometheus.CounterVec
	usageTokens  *prometheus.CounterVec
	usageLatency *prometheus.HistogramVec
}

// New builds the metrics of one controller. The state reader may be nil: the
// state gauges then stay empty, and the event counters still work.
func New(cfg config.Config, state StateReader) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg:       reg,
		cfg:       cfg,
		state:     state,
		providers: configuredProviders(cfg),
		aliases:   configuredAliases(cfg),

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
		migrations: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "db_migrations_applied",
			Help:      "Database migrations applied by this process at startup.",
		}),

		pollAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "poll_attempts_total",
			Help:      "Quota poll attempts, one per attempt including retries.",
		}, []string{"provider"}),
		pollErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "poll_errors_total",
			Help:      "Quota poll attempts that established no usable quota.",
		}, []string{"provider", "error_class"}),
		pollDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "poll_duration_seconds",
			Help:      "Duration of one quota poll attempt, including the persistence of its result.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"provider"}),

		routeDecisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "route_decisions_total",
			Help:      "Routing decisions, by outcome (selected, no_route or error).",
		}, []string{"provider", "alias", "task_class", "outcome"}),
		routeSwitches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "route_switches_total",
			Help:      "Sessions that moved from one provider to another.",
		}, []string{"from_provider", "to_provider"}),
		routeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "route_duration_seconds",
			Help:      "Duration of one routing decision.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"provider", "alias"}),

		usageReports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "local_usage_reports_total",
			Help:      "Locally observed usage reports. Local usage is never provider subscription quota.",
		}, []string{"provider", "task_class", "outcome", "error_class"}),
		usageTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "local_usage_tokens_total",
			Help:      "Locally observed tokens, by channel. Local usage is never provider subscription quota.",
		}, []string{"provider", "kind"}),
		usageLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "local_usage_latency_seconds",
			Help:      "Reported request latency of a locally observed attempt.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"provider"}),
	}
	reg.MustRegister(
		m.quotaState, m.quotaReason, m.quotaRemaining, m.quotaLimit, m.quotaAge,
		m.healthState, m.healthReason, m.healthAge, m.cooldown, m.stateErrors, m.migrations,
		m.pollAttempts, m.pollErrors, m.pollDuration,
		m.routeDecisions, m.routeSwitches, m.routeDuration,
		m.usageReports, m.usageTokens, m.usageLatency,
	)
	return m
}

// Handler returns the scrape handler. Every scrape refreshes the state gauges
// from the persisted poll cycles first, so what a scraper reads is the same
// observation the status endpoint reads.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.refresh(r.Context())
		promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}).ServeHTTP(w, r)
	})
}

// refresh re-reads the state and republishes the state gauges. A provider
// that disappeared leaves no series behind: the gauges are reset first, so a
// stale provider cannot keep a stale state visible.
func (m *Metrics) refresh(ctx context.Context) {
	m.quotaState.Reset()
	m.quotaReason.Reset()
	m.quotaRemaining.Reset()
	m.quotaLimit.Reset()
	m.quotaAge.Reset()
	m.healthState.Reset()
	m.healthReason.Reset()
	m.healthAge.Reset()
	m.cooldown.Reset()

	if m.state == nil {
		return
	}
	cycles, err := m.state.PollCycles(ctx)
	if err != nil {
		m.stateErrors.Inc()
		return
	}
	now := time.Now().UTC()
	bound := m.staleAfter()
	for provider, cycle := range cycles {
		m.quotaProvider(provider, cycle, now, bound)
		m.healthProvider(provider, cycle, now, bound)
	}
	if c, ok := m.state.(interface{ MigrationsApplied() int }); ok {
		m.migrations.Set(float64(c.MigrationsApplied()))
	}
}

// quotaProvider publishes the subscription quota of one provider. The state is
// the actionable one — the same judgement the selector and the status endpoint
// make — so a stale or unusable observation reads as UNKNOWN, never as zero
// remaining.
func (m *Metrics) quotaProvider(provider string, cycle store.PollCycle, now time.Time, bound time.Duration) {
	p := m.providerLabel(provider)
	snap := application.QuotaAt(cycle.Snapshot, cycle.AttemptAt, now, bound, m.cfg.Routing.LowQuotaThreshold)
	state, reason := snap.StateAt(now, bound)

	m.quotaState.WithLabelValues(p, m.sourceLabel(snap.Source), m.quotaStateLabel(state)).Set(1)
	if state == quota.QuotaUnknown {
		// An unknown quota has no usable number to report, and the reason is
		// the whole content of the observation.
		m.quotaReason.WithLabelValues(p, m.quotaReasonLabel(reason)).Set(1)
		return
	}
	for _, w := range snap.Windows {
		win := m.windowLabel(w.Name)
		if w.Remaining != nil {
			m.quotaRemaining.WithLabelValues(p, win).Set(*w.Remaining)
		}
		if w.Limit != nil {
			m.quotaLimit.WithLabelValues(p, win).Set(*w.Limit)
		}
	}
	if !snap.ObservedAt.IsZero() {
		m.quotaAge.WithLabelValues(p).Set(now.Sub(snap.ObservedAt).Seconds())
	}
}

// healthProvider publishes the health of one provider, under the same
// freshness rule as the quota: an observation that is not actionable reads as
// UNKNOWN, so the endpoint cannot report a provider healthy that nothing has
// heard from lately.
func (m *Metrics) healthProvider(provider string, cycle store.PollCycle, now time.Time, bound time.Duration) {
	p := m.providerLabel(provider)
	state := application.ProviderStateFromStore(cycle.Health)
	health := state.Health
	if quota.ClassifyHealth(state.ObservedAt, now, bound) != quota.HealthFresh {
		health = quota.HealthUnknown
	}
	m.healthState.WithLabelValues(p, m.healthStateLabel(health)).Set(1)
	if r := state.Reason(); r != "" {
		m.healthReason.WithLabelValues(p, m.healthReasonLabel(r)).Set(1)
	}
	if !state.ObservedAt.IsZero() {
		m.healthAge.WithLabelValues(p).Set(now.Sub(state.ObservedAt).Seconds())
	}
	cooldown := 0.0
	if state.CooldownActive(now) {
		cooldown = 1
	}
	m.cooldown.WithLabelValues(p).Set(cooldown)
}

// PollAttempt records one quota poll attempt. It implements the observer of
// the poll package.
func (m *Metrics) PollAttempt(provider string, attempt int, success bool, quotaReason, healthReason string, duration time.Duration) {
	p := m.providerLabel(provider)
	m.pollAttempts.WithLabelValues(p).Inc()
	m.pollDuration.WithLabelValues(p).Observe(duration.Seconds())
	if !success {
		m.pollErrors.WithLabelValues(p, m.pollErrorClass(quotaReason, healthReason)).Inc()
	}
}

// RouteDecision records one routing decision. It implements the observer of
// the application package.
func (m *Metrics) RouteDecision(outcome, provider, alias, taskClass string, duration time.Duration) {
	p := m.providerLabel(provider)
	a := m.aliasLabel(alias)
	m.routeDecisions.WithLabelValues(p, a, m.taskClassLabel(taskClass), m.outcomeLabel(outcome)).Inc()
	m.routeDuration.WithLabelValues(p, a).Observe(duration.Seconds())
}

// RouteSwitch records that a session moved from one provider to another.
func (m *Metrics) RouteSwitch(fromProvider, toProvider string) {
	m.routeSwitches.WithLabelValues(m.providerLabel(fromProvider), m.providerLabel(toProvider)).Inc()
}

// UsageReport records one locally observed usage report. The counts are what
// this installation saw of its own request; they say nothing about how much
// subscription quota is left, and the metric names keep the two apart.
func (m *Metrics) UsageReport(rec store.UsageRecord) {
	p := m.providerLabel(rec.Provider)
	m.usageReports.WithLabelValues(p, m.taskClassLabel(rec.TaskClass), m.outcomeLabel(string(rec.Outcome)), m.errorClassLabel(string(rec.ErrorClass))).Inc()
	if rec.InputTokens != nil {
		m.usageTokens.WithLabelValues(p, "input").Add(float64(*rec.InputTokens))
	}
	if rec.OutputTokens != nil {
		m.usageTokens.WithLabelValues(p, "output").Add(float64(*rec.OutputTokens))
	}
	if rec.LatencyMS != nil {
		m.usageLatency.WithLabelValues(p).Observe(float64(*rec.LatencyMS) / 1000)
	}
}

// staleAfter is the freshness bound of an observation: three polling
// intervals, the same bound the selector and the status endpoint apply.
func (m *Metrics) staleAfter() time.Duration {
	interval := m.cfg.Polling.Interval
	if interval <= 0 {
		return 90 * time.Second
	}
	return 3 * interval
}
