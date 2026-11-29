// The performance preference of issue #25, wired into the route use case.
//
// The selector never reads the database: it compares the records the caller
// hands it. This file is the caller. It reads the canonical request/outcome
// events (#23), aggregates them over the configured window with the analysis
// of #24, and hands the selector one record per candidate.
//
// Everything here is best effort. A store that cannot be read, a window with
// no events, a summary with too few samples: none of it fails a request. The
// performance preference is a soft preference, so a missing measurement means
// the configured order decides — it never means a fabricated zero.
package application

import (
	"context"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// PerformanceStore reads the canonical events a performance summary is derived
// from and the per-session hysteresis state.
type PerformanceStore interface {
	QueryUsageForAnalysis(ctx context.Context, q store.UsageAnalysisQuery) ([]store.UsageRecord, error)
	PerformanceSession(ctx context.Context, sessionID string) (store.PerformanceSessionState, bool, error)
	SavePerformanceSessionState(ctx context.Context, p store.PerformanceSessionState) error
	DeletePerformanceSession(ctx context.Context, sessionID string) error
}

// performanceEvidence is the performance evidence one decision is made from.
type performanceEvidence struct {
	// Records are the summaries the selector compares, keyed by alias and task
	// class. They are empty when the preference has no evidence to compare.
	Records map[string]routing.PerformanceRecord
	// Hysteresis is the session's performance state: the route the preference
	// prefers, when it last switched and until when the cooldown blocks
	// another switch.
	Hysteresis routing.PerformanceHysteresis
	// Truncated reports that the read hit its limit, so the evidence describes
	// the newest events of the window and not the window itself.
	Truncated bool
}

// loadPerformance reads the performance evidence for one decision: the
// summaries of the window and the session's hysteresis state.
//
// Both reads are optional. A failure leaves the preference with no evidence,
// which means the configured order decides — the same outcome as a deployment
// that never enabled performance.
//
// A read that hits its limit is not evidence about the configured window: it
// describes the newest events of it. Such a read is reported as truncated and
// may not be compared, so the decision keeps the route it has and waits for a
// complete read.
func (s *RouteService) loadPerformance(ctx context.Context, sessionID, taskClass string, now time.Time) performanceEvidence {
	policy := s.cfg.Catalogue().Performance
	if !policy.Enabled || s.performance == nil {
		return performanceEvidence{}
	}
	limit := store.MaxUsageAnalysisLimit
	records, err := s.performance.QueryUsageForAnalysis(ctx, store.UsageAnalysisQuery{
		Since: now.Add(-policy.Window),
		Until: now,
		Limit: limit,
	})
	if err != nil {
		s.warn("read usage events for performance analysis", err)
		records = nil
	}
	evidence := performanceEvidence{}
	if len(records) >= limit {
		// shortcut: the store cannot say whether more events were left out, so a
		// read that returned exactly the limit counts as truncated. It is the
		// same convention the report uses; upgrade it when the store returns
		// the total row count alongside the rows.
		evidence.Truncated = true
		s.warnf("performance evidence read was truncated", "limit", limit, "window", policy.Window)
	} else {
		evidence.Records = performanceRecords(records, s.cfg.Catalogue(), policy, now)
	}

	state, ok, err := s.performance.PerformanceSession(ctx, sessionID)
	if err != nil {
		s.warn("read performance session state", err)
		return evidence
	}
	if !ok {
		return evidence
	}
	evidence.Hysteresis = routing.PerformanceHysteresis{
		Route:         state.Route,
		SwitchedAt:    state.SwitchedAt,
		CooldownUntil: state.CooldownUntil,
	}
	return evidence
}

// savePerformanceState persists the hysteresis state the decision left behind.
//
// The write is best effort: the preference is soft, so a failed write must not
// fail a request that was already decided. It costs at most the hysteresis —
// the next decision sees an older state, so the cooldown may have expired
// without the switch that set it being remembered.
func (s *RouteService) savePerformanceState(ctx context.Context, sessionID string, d routing.Decision) {
	if s.performance == nil || d.Performance == nil || d.Performance.Hysteresis == nil {
		return
	}
	h := d.Performance.Hysteresis
	err := s.performance.SavePerformanceSessionState(ctx, store.PerformanceSessionState{
		SessionID:     sessionID,
		Route:         h.Route,
		SwitchedAt:    h.SwitchedAt,
		CooldownUntil: h.CooldownUntil,
		UpdatedAt:     time.Now().UTC(),
	})
	if err != nil {
		s.warn("save performance session state", err)
	}
}

// releasePerformanceState drops the hysteresis state of a released session.
//
// The state belongs to the session: a released session leaves no preferred
// route and no cooldown behind, so a session id that is used again inside the
// retention period starts without an inherited routing preference.
//
// The delete is best effort, like the save: the preference is soft, so a
// failed cleanup must not fail the release. It is said out loud instead.
func (s *RouteService) releasePerformanceState(ctx context.Context, sessionID string) {
	if s.performance == nil {
		return
	}
	if err := s.performance.DeletePerformanceSession(ctx, sessionID); err != nil {
		s.warn("delete performance session state", err)
	}
}

// performanceRecords turns the canonical events into the records the selector
// compares.
//
// Every group of the analysis becomes one record per task class it covers: the
// breakdown for a class, and the aggregate over all classes. A group with too
// few samples, or with an observation older than the freshness bound, has no
// record at all — the selector treats a missing record as UNKNOWN, and a
// record with a made-up score would not be UNKNOWN, it would be wrong.
func performanceRecords(recs []store.UsageRecord, catalogue settings.Catalogue, policy settings.Performance, now time.Time) map[string]routing.PerformanceRecord {
	if len(recs) == 0 {
		return nil
	}
	report := performance.Analyze(PerformanceObservations(recs, catalogue), performance.Options{
		Now:        now,
		Window:     policy.Window,
		MinSamples: policy.MinSamples,
		MaxAge:     policy.MaxAge,
	})
	out := make(map[string]routing.PerformanceRecord, len(report.Groups))
	for _, g := range report.Groups {
		value, samples := g.MetricValue(policy.Metric)
		if value == nil {
			continue
		}
		out[routing.PerformanceKey(g.Model, g.TaskClass)] = routing.PerformanceRecord{
			Alias:      g.Model,
			Provider:   g.Provider,
			Score:      *value,
			Fresh:      true,
			Sufficient: true,
			ObservedAt: g.NewestObservation,
			Metric:     policy.Metric,
			TaskClass:  g.TaskClass,
			Samples:    samples,
			Span:       g.Span(),
			Window:     policy.Window,
		}
	}
	return out
}

// PerformanceObservations maps the stored events onto the analysis input.
//
// The model of an event is resolved to the catalogue alias that serves it, so
// the analysis groups by the candidate the selector compares and not by the
// string the reporter happened to use. An event that names no configured alias
// keeps the model it named: it is not evidence about any candidate, so the
// selector never looks at it, but the historical report still shows it.
func PerformanceObservations(recs []store.UsageRecord, catalogue settings.Catalogue) []performance.Observation {
	resolve := aliasResolver(catalogue)
	out := make([]performance.Observation, 0, len(recs))
	for _, r := range recs {
		model, ok := resolve(r.Model, r.Provider)
		if !ok {
			model = strings.TrimSpace(r.Model)
		}
		out = append(out, performance.Observation{
			Provider:   r.Provider,
			Model:      model,
			TaskClass:  r.TaskClass,
			RequestID:  r.RequestID,
			Attempt:    r.Attempt,
			Outcome:    performance.ClassOf(string(r.Outcome)),
			ErrorClass: string(r.ErrorClass),
			LatencyMS:  r.LatencyMS,
			TTFTMS:     r.TTFTMS,
			ObservedAt: r.ObservedAt,
		})
	}
	return out
}

// aliasResolver maps the model an event named onto the catalogue alias that
// serves it.
//
// A report may name the alias or the model id, so both are accepted. The
// provider has to match the alias's own provider: an event served by one
// provider is not evidence about another provider's alias.
func aliasResolver(catalogue settings.Catalogue) func(model, provider string) (string, bool) {
	byAlias := map[string]string{}
	byModel := map[string]string{}
	byModelAny := map[string]string{}
	for _, alias := range settings.SortedAliases(catalogue.ModelAliases) {
		m := catalogue.ModelAliases[alias]
		byAlias[alias] = alias
		if _, ok := byModel[m.Provider()+"\x00"+m.Model]; !ok {
			byModel[m.Provider()+"\x00"+m.Model] = alias
		}
		if _, ok := byModelAny[m.Model]; !ok {
			byModelAny[m.Model] = alias
		}
	}
	return func(model, provider string) (string, bool) {
		model = strings.TrimSpace(model)
		if model == "" {
			return "", false
		}
		provider = strings.TrimSpace(provider)
		if alias, ok := byAlias[model]; ok {
			if provider == "" || catalogue.ModelAliases[alias].Provider() == provider {
				return alias, true
			}
			return "", false
		}
		if provider != "" {
			if alias, ok := byModel[provider+"\x00"+model]; ok {
				return alias, true
			}
		}
		alias, ok := byModelAny[model]
		if !ok {
			return "", false
		}
		if provider != "" && catalogue.ModelAliases[alias].Provider() != provider {
			return "", false
		}
		return alias, true
	}
}
