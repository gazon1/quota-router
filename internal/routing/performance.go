package routing

import (
	"time"

	"github.com/gazon1/quota-router/internal/settings"
)

// The performance preference of issue #25.
//
// Performance is a soft preference inside the existing decision flow. It is
// consulted after the hard constraints, after a viable session affinity and
// after the configured provider and model priorities, and it may only break a
// tie among candidates the configured preference does not distinguish.
//
// Four rules make it safe:
//
//   - Only comparable summaries are compared: the same metric, the same task
//     class, the same observation window, enough samples and a fresh
//     observation. A summary that fails any of them is UNKNOWN, never zero.
//   - The evidence has to be sustained: the observations a summary rests on
//     have to be spread over at least the configured sustained window. A burst
//     of requests is not a sustained advantage.
//   - A challenger has to be measurably better by the configured threshold
//     before it may displace the current route, and a performance-driven
//     switch starts a cooldown.
//   - A hard-ineligible route is never kept because of the hysteresis.

// PerformanceHysteresis is the per-session state the performance preference
// needs. It holds no measurement: the summary is derived from the canonical
// events on every decision, so a row that outlives its evidence cannot make
// the selector read an old number.
type PerformanceHysteresis struct {
	// Route is the alias performance currently prefers. Empty when the
	// preference has not displaced the configured order yet.
	Route string `json:"route,omitempty"`
	// SwitchedAt is when the last performance-driven switch happened. It is
	// nil when the session never switched because of performance.
	SwitchedAt *time.Time `json:"switched_at,omitempty"`
	// CooldownUntil is until when the session may not switch again because of
	// that switch. It is nil when there is no cooldown.
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// PerformanceExplanation says what the performance preference did with a
// decision: whether it was considered, what it compared, and why it did or did
// not change the route.
type PerformanceExplanation struct {
	// Considered reports that the preference was consulted at all.
	Considered bool `json:"considered"`
	// Influenced reports that the preference changed the route.
	Influenced bool `json:"influenced"`
	// Metric is the measurement the comparison used.
	Metric string `json:"metric,omitempty"`
	// Window is the observation window the compared summaries cover.
	Window string `json:"window,omitempty"`
	// TaskClass is the task class the compared summaries cover. Empty is the
	// aggregate over all task classes.
	TaskClass string `json:"task_class,omitempty"`
	// MinSamples is the sample count a summary needs before it may be used.
	MinSamples int `json:"min_samples,omitempty"`
	// Base is the route the comparison started from.
	Base *PerformanceComparison `json:"base,omitempty"`
	// Candidate is the alias that was compared against the base.
	Candidate *PerformanceComparison `json:"candidate,omitempty"`
	// ImprovementMS is the absolute difference between the two, in
	// milliseconds. It is nil when no comparison was possible.
	ImprovementMS *float64 `json:"improvement_ms,omitempty"`
	// ImprovementRatio is the same difference as a fraction of the base.
	ImprovementRatio *float64 `json:"improvement_ratio,omitempty"`
	// ThresholdMS and ThresholdRatio are the configured thresholds the
	// difference had to reach.
	ThresholdMS    float64 `json:"threshold_ms,omitempty"`
	ThresholdRatio float64 `json:"threshold_ratio,omitempty"`
	// Reason says what the comparison concluded.
	Reason string `json:"reason,omitempty"`
	// Blocked names the rule that stopped a switch that was otherwise
	// warranted: "sustained_window", "cooldown" or "truncated".
	Blocked string `json:"blocked,omitempty"`
	// Hysteresis is the state the decision left behind.
	Hysteresis *PerformanceHysteresis `json:"hysteresis,omitempty"`
}

// PerformanceComparison is one side of a performance comparison.
type PerformanceComparison struct {
	Alias      string    `json:"alias"`
	Provider   string    `json:"provider"`
	Score      float64   `json:"score"`
	Samples    int       `json:"samples"`
	ObservedAt time.Time `json:"observed_at"`
	// Span is how far the observations behind the score are spread over time.
	// It is what makes a sustained advantage visible.
	Span time.Duration `json:"span,omitempty"`
}

// performanceOutcome is the result of the performance tie-break.
type performanceOutcome struct {
	// selected is the alias the preference prefers. Empty when it prefers
	// none, and then the configured order decides.
	selected string
	// influenced reports that the preference changed the route.
	influenced bool
	// explanation says what the preference did.
	explanation *PerformanceExplanation
	// hysteresis is the state the decision leaves behind.
	hysteresis PerformanceHysteresis
}

// evaluatePerformance applies the performance preference to the candidates the
// configured order left equivalent.
//
// The winner is the configured-order winner: the route the deterministic order
// picks. The equivalents are the candidates that preference does not
// distinguish from it — the same provider priority, the same request
// preference rank, and either a different provider or the same model priority.
// A candidate the configured order already distinguishes is never compared:
// performance does not reorder what the operator ordered.
//
// The base of the comparison is the route performance currently prefers, as
// long as that route is still among the equivalent candidates and still has
// usable evidence. Otherwise the configured-order winner is the base. Whoever
// wants to become the preferred route — a faster candidate, or a provider that
// recovered — has to beat that base by the configured thresholds, with evidence
// that is fresh, complete enough and spread over the sustained window.
func (s Selector) evaluatePerformance(cs []candidate, req RouteRequest, state SelectState, winner candidate, equivalents []candidate) performanceOutcome {
	policy := s.Catalogue.Performance
	now := state.Now
	hyst := state.PerformanceHysteresis
	taskClass := string(req.TaskClass)

	out := performanceOutcome{hysteresis: hyst}
	if !policy.Enabled {
		return out
	}
	expl := &PerformanceExplanation{
		Considered:     true,
		Metric:         string(policy.Metric),
		Window:         policy.Window.String(),
		TaskClass:      taskClass,
		MinSamples:     policy.MinSamples,
		ThresholdMS:    policy.MinImprovementMS,
		ThresholdRatio: policy.MinImprovementRatio,
	}
	out.explanation = expl

	// The route performance prefers is only a reference while it is still
	// viable and still among the equivalent candidates. A route the hard
	// constraints removed is never kept because of the hysteresis.
	route := hyst.Route
	if route != "" && !aliasAmong(equivalents, route) {
		route = ""
		hyst.Route = ""
	}
	base := route
	if base == "" {
		base = winner.Alias
	}
	if state.PerformanceTruncated {
		// The evidence was read from a truncated query, so it describes the
		// newest events of the window and not the window itself. It may not be
		// compared: the session keeps the route it holds and the preference
		// waits for a complete read.
		expl.Blocked = "truncated"
		expl.Reason = "the performance evidence read was truncated, so it does not cover the observation window"
		out.selected = base
		out.hysteresis = hyst
		return out
	}
	baseRec, baseOK := s.usablePerformance(state, policy, base, taskClass)
	if !baseOK {
		if route != "" {
			// The preferred route lost its evidence: the deterministic order
			// takes over and the preference starts over.
			hyst.Route = ""
			base = winner.Alias
		}
		expl.Reason = "no usable performance summary for the current route"
		out.selected = base
		out.hysteresis = hyst
		return out
	}
	expl.Base = comparison(base, baseRec)
	if !sustained(baseRec, policy) {
		// The evidence behind the current route is too young to support a
		// sustained decision, so nothing may displace it yet.
		expl.Blocked = "sustained_window"
		expl.Reason = "the evidence for the current route does not span the sustained window"
		out.selected = base
		out.hysteresis = hyst
		return out
	}

	// The challenger is the best candidate that is measurably better than the
	// base. An exact tie keeps the base: the configured order wins.
	var (
		challenger     candidate
		challengerRec  PerformanceRecord
		haveChallenger bool
		notSustained   bool
	)
	for _, c := range equivalents {
		if c.Alias == base {
			continue
		}
		rec, ok := s.usablePerformance(state, policy, c.Alias, taskClass)
		if !ok {
			continue
		}
		// Like with like: a breakdown for one task class and the aggregate
		// over all classes are different measurements and are not compared
		// with each other.
		if rec.TaskClass != baseRec.TaskClass {
			continue
		}
		if !sustained(rec, policy) {
			notSustained = true
			continue
		}
		if rec.Score >= baseRec.Score {
			continue
		}
		if !haveChallenger || rec.Score < challengerRec.Score {
			challenger, challengerRec, haveChallenger = c, rec, true
		}
	}
	if !haveChallenger {
		switch {
		case notSustained:
			expl.Blocked = "sustained_window"
			expl.Reason = "the challenger's evidence does not span the sustained window"
		default:
			expl.Reason = "no candidate is measurably better than the current route"
		}
		out.selected = base
		out.hysteresis = hyst
		return out
	}
	expl.Candidate = comparison(challenger.Alias, challengerRec)

	improvement := baseRec.Score - challengerRec.Score
	ratio := 0.0
	if baseRec.Score > 0 {
		ratio = improvement / baseRec.Score
	}
	expl.ImprovementMS = &improvement
	expl.ImprovementRatio = &ratio

	// Every configured threshold has to be reached: one threshold may be
	// configured, and then it decides alone.
	qualified := (policy.MinImprovementMS <= 0 || improvement >= policy.MinImprovementMS) &&
		(policy.MinImprovementRatio <= 0 || ratio >= policy.MinImprovementRatio)
	if !qualified {
		expl.Reason = "the improvement does not reach the configured threshold"
		out.selected = base
		out.hysteresis = hyst
		return out
	}
	if hyst.CooldownUntil != nil && now.Before(*hyst.CooldownUntil) {
		expl.Blocked = "cooldown"
		expl.Reason = "the post-switch cooldown blocks another switch"
		out.selected = base
		out.hysteresis = hyst
		return out
	}

	// The switch happens: the challenger becomes the route and the cooldown
	// starts.
	switched := now
	until := now.Add(policy.Cooldown)
	hyst.Route = challenger.Alias
	hyst.SwitchedAt = &switched
	hyst.CooldownUntil = &until
	expl.Influenced = true
	expl.Reason = "the challenger is measurably better on sustained evidence"
	out.selected = challenger.Alias
	out.influenced = true
	out.hysteresis = hyst
	return out
}

// notConsulted explains a decision in which the performance preference was
// never consulted, because a stage before it decided the route. The audit
// record has to say that: a missing explanation would read like an absent
// measurement.
func (s Selector) notConsulted(req RouteRequest, reason string) *PerformanceExplanation {
	policy := s.Catalogue.Performance
	if !policy.Enabled {
		return nil
	}
	return &PerformanceExplanation{
		Considered:     false,
		Metric:         string(policy.Metric),
		Window:         policy.Window.String(),
		TaskClass:      string(req.TaskClass),
		MinSamples:     policy.MinSamples,
		ThresholdMS:    policy.MinImprovementMS,
		ThresholdRatio: policy.MinImprovementRatio,
		Reason:         reason,
	}
}

// PerformanceKey is the key a performance record is stored under: the alias and
// the task class the summary covers.
//
// The task class is part of the key because two summaries of the same alias
// cover different work: the one for "coding" and the aggregate over all
// classes are not the same measurement. An empty task class is the aggregate.
func PerformanceKey(alias, taskClass string) string {
	return alias + "\x00" + taskClass
}

// usablePerformance reports whether a record may be compared.
//
// The record for the request's task class is preferred; the aggregate over all
// task classes is the fallback for an alias that has no breakdown for the
// class. Which of the two is used is the record's scope, and two records of
// different scopes are never compared with each other.
//
// A record is comparable when it is fresh, has enough samples, measures the
// configured metric over the configured window, and covers the request's task
// class. A record that fails any of these is UNKNOWN: it is not a zero, and it
// never competes with a real measurement.
func (s Selector) usablePerformance(state SelectState, policy settings.Performance, alias, taskClass string) (PerformanceRecord, bool) {
	if !policy.Enabled {
		return PerformanceRecord{}, false
	}
	rec, ok := state.Performance[PerformanceKey(alias, taskClass)]
	if !ok {
		rec, ok = state.Performance[PerformanceKey(alias, "")]
	}
	if !ok || !rec.Fresh || !rec.Sufficient {
		return PerformanceRecord{}, false
	}
	if rec.ObservedAt.IsZero() {
		return PerformanceRecord{}, false
	}
	age := state.Now.Sub(rec.ObservedAt.UTC())
	if age < 0 || age > policy.MaxAge {
		return PerformanceRecord{}, false
	}
	if rec.Metric != policy.Metric {
		return PerformanceRecord{}, false
	}
	if rec.TaskClass != taskClass && rec.TaskClass != "" {
		return PerformanceRecord{}, false
	}
	if rec.Samples < policy.MinSamples {
		return PerformanceRecord{}, false
	}
	if rec.Window != policy.Window {
		return PerformanceRecord{}, false
	}
	return rec, true
}

// sustained reports whether the evidence behind a record is spread over the
// configured sustained window.
//
// The samples of a record have to come from a sustained period: a burst of
// requests in one minute says something about that minute, and a decision that
// rests on it would react to a moment rather than to a trend.
func sustained(rec PerformanceRecord, policy settings.Performance) bool {
	if policy.SustainedWindow <= 0 {
		return true
	}
	return rec.Span >= policy.SustainedWindow
}

// comparison describes one side of a comparison.
func comparison(alias string, rec PerformanceRecord) *PerformanceComparison {
	return &PerformanceComparison{
		Alias:      alias,
		Provider:   rec.Provider,
		Score:      rec.Score,
		Samples:    rec.Samples,
		ObservedAt: rec.ObservedAt.UTC(),
		Span:       rec.Span,
	}
}

// aliasAmong reports whether the alias is in the list.
func aliasAmong(cs []candidate, alias string) bool {
	for _, c := range cs {
		if c.Alias == alias {
			return true
		}
	}
	return false
}
