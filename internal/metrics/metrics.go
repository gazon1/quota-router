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
// The metrics come in two kinds, and they live apart. The event counters are
// written when an event happens — a poll attempt, a routing decision, a stored
// usage report. The state gauges are rebuilt from the persisted poll state on
// every scrape, so they describe the same observation the status endpoint
// reads and cannot drift from it.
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

	"github.com/gazon1/quota-router/internal/config"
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
	vocab vocab

	// state publishes the state gauges: the quota and health of every
	// provider, read from the persisted poll cycles at scrape time.
	state *stateCollector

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

	migrations prometheus.Gauge
}

// New builds the metrics of one controller. The state reader may be nil: the
// state gauges then stay empty, and the event counters still work.
func New(cfg config.Config, state StateReader) *Metrics {
	reg := prometheus.NewRegistry()
	v := newVocab(cfg)
	m := &Metrics{
		reg:   reg,
		vocab: v,
		state: newStateCollector(cfg, v, state),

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

		migrations: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "db_migrations_applied_at_startup",
			Help:      "Database migrations this process applied at startup. 0 when the schema was already current.",
		}),
	}
	reg.MustRegister(append(m.state.collectors(),
		m.pollAttempts, m.pollErrors, m.pollDuration,
		m.routeDecisions, m.routeSwitches, m.routeDuration,
		m.usageReports, m.usageTokens, m.usageLatency,
		m.migrations,
	)...)
	// The migrations were applied before the first scrape, so the count is
	// known already and does not change while the process runs.
	if c, ok := state.(interface{ MigrationsApplied() int }); ok {
		m.migrations.Set(float64(c.MigrationsApplied()))
	}
	return m
}

// Handler returns the scrape handler.
//
// The exposition is served on GET /metrics only. Every other path and method
// gets the mux's own not-found and method-not-allowed reply, so the endpoint
// answers scrapes and nothing else.
//
// Every scrape refreshes the state gauges from the persisted poll cycles
// first, so what a scraper reads is the same observation the status endpoint
// reads.
func (m *Metrics) Handler() http.Handler {
	h := promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		m.state.serve(r.Context(), w, r, h)
	})
	return mux
}

// PollAttempt records one quota poll attempt. It implements the observer of
// the poll package.
func (m *Metrics) PollAttempt(provider string, attempt int, success bool, quotaReason, healthReason string, duration time.Duration) {
	p := m.vocab.providerLabel(provider)
	m.pollAttempts.WithLabelValues(p).Inc()
	m.pollDuration.WithLabelValues(p).Observe(duration.Seconds())
	if !success {
		m.pollErrors.WithLabelValues(p, pollErrorClass(quotaReason, healthReason)).Inc()
	}
}

// RouteDecision records one routing decision. It implements the observer of
// the application package.
func (m *Metrics) RouteDecision(outcome, provider, alias, taskClass string, duration time.Duration) {
	p := m.vocab.providerLabel(provider)
	a := m.vocab.aliasLabel(alias)
	m.routeDecisions.WithLabelValues(p, a, taskClassLabel(taskClass), outcomeLabel(outcome)).Inc()
	m.routeDuration.WithLabelValues(p, a).Observe(duration.Seconds())
}

// RouteSwitch records that a session moved from one provider to another.
func (m *Metrics) RouteSwitch(fromProvider, toProvider string) {
	m.routeSwitches.WithLabelValues(m.vocab.providerLabel(fromProvider), m.vocab.providerLabel(toProvider)).Inc()
}

// UsageReport records one locally observed usage report. The counts are what
// this installation saw of its own request; they say nothing about how much
// subscription quota is left, and the metric names keep the two apart.
//
// Only a report that became a stored observation reaches this method: a
// redelivery wrote nothing, so counting it would make the metrics disagree
// with the database.
func (m *Metrics) UsageReport(rec store.UsageRecord) {
	p := m.vocab.providerLabel(rec.Provider)
	m.usageReports.WithLabelValues(p, taskClassLabel(rec.TaskClass), outcomeLabel(string(rec.Outcome)), errorClassLabel(string(rec.ErrorClass))).Inc()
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
