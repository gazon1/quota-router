package routing

import (
	"fmt"
	"sort"
	"strings"
)

// ranking is the outcome of ranking the candidates: the order the selector
// offers them in, what influenced the order, and the state the performance
// preference leaves behind.
type ranking struct {
	// ordered is the candidate set in evaluation order.
	ordered []candidate
	// prefInfluenced reports that the configured preference decided the
	// winner.
	prefInfluenced bool
	// perfInfluenced reports that the performance preference decided the
	// winner.
	perfInfluenced bool
	// reasons explains the ranking.
	reasons []string
	// selection is the reason the winner won.
	selection string
	// performance explains what the performance preference did.
	performance *PerformanceExplanation
	// hysteresis is the performance state the decision leaves behind.
	hysteresis PerformanceHysteresis
}

// rankedCandidate is a candidate with the configured preference facts the
// ordering is built from.
type rankedCandidate struct {
	c               candidate
	providerRank    int
	modelRank       int
	hasProviderPref bool
	hasModelPref    bool
	prefRank        int
}

// rankCandidates orders the eligible candidates.
//
// The ranking has two phases. The first is the configured order: provider
// priority, then model priority within the provider, then the request
// preference. The second is the performance preference, and it may only break a
// tie the configured order left open.
//
// The two phases never mix: the configured order decides which candidates are
// even comparable, and performance decides only among the ones it may.
func (s Selector) rankCandidates(cs []candidate, req RouteRequest, state SelectState) ranking {
	if len(cs) == 0 {
		return ranking{}
	}
	rankedList := make([]rankedCandidate, 0, len(cs))
	hasConfiguredPref := len(s.Catalogue.Routing.Providers) > 0
	for _, c := range cs {
		r := rankedCandidate{c: c, providerRank: int(^uint(0) >> 1), modelRank: int(^uint(0) >> 1)}
		if rp, ok := s.Catalogue.Routing.Providers[c.Provider]; ok {
			r.providerRank = rp.Priority
			r.hasProviderPref = true
			if mp, ok := rp.Models[c.Alias]; ok {
				r.modelRank = mp
				r.hasModelPref = true
			}
		}
		r.prefRank = preferenceRank(req.Preference, c)
		rankedList = append(rankedList, r)
	}

	// The configured order. Provider priorities tie: ties are broken by
	// provider name deterministically, then model priority applies only within
	// the same provider. Model priorities are scoped to a provider and must
	// not be compared across providers (#53). The request preference is a soft
	// signal: it cannot override configured priority and is evaluated only
	// among equal-priority candidates.
	sort.SliceStable(rankedList, func(i, j int) bool {
		a, b := rankedList[i], rankedList[j]
		if a.providerRank != b.providerRank {
			return a.providerRank < b.providerRank
		}
		if a.c.Provider != b.c.Provider {
			return a.c.Provider < b.c.Provider
		}
		if a.modelRank != b.modelRank {
			return a.modelRank < b.modelRank
		}
		if a.prefRank != b.prefRank {
			return a.prefRank < b.prefRank
		}
		return a.c.Alias < b.c.Alias
	})

	winner := rankedList[0]
	equivalents := equivalentCandidates(rankedList, winner)

	out := ranking{}
	perf := s.evaluatePerformance(cs, req, state, winner.c, equivalents)
	out.performance = perf.explanation
	out.hysteresis = perf.hysteresis
	if perf.explanation != nil {
		// The explanation carries the state the decision leaves behind, so the
		// caller can persist it without knowing how the preference works.
		h := perf.hysteresis
		perf.explanation.Hysteresis = &h
	}

	ordered := make([]candidate, 0, len(rankedList))
	for _, r := range rankedList {
		ordered = append(ordered, r.c)
	}
	if perf.selected != "" {
		// The performance preference owns the route it prefers: it becomes
		// the first candidate, whether it just won the comparison or already
		// held the route.
		for i, c := range ordered {
			if c.Alias == perf.selected {
				ordered = append([]candidate{c}, append(ordered[:i:i], ordered[i+1:]...)...)
				break
			}
		}
	}
	out.ordered = ordered

	selected := ordered[0]
	selectedRank := rankedList[0]
	if perf.selected != "" {
		for _, r := range rankedList {
			if r.c.Alias == perf.selected {
				selectedRank = r
				break
			}
		}
	}
	// The preference had a say in the decision when it switched the route or
	// when the route it prefers is not the one the configured order picks on
	// its own.
	//
	// A truncated read is no say at all: the evidence does not cover the
	// window, so the preference may not claim that it broke a tie. The
	// session keeps the route it holds, and the explanation says why.
	truncated := perf.explanation != nil && perf.explanation.Blocked == "truncated"
	out.perfInfluenced = perf.influenced || (!truncated && perf.selected != "" && perf.selected != winner.c.Alias)

	out.prefInfluenced = hasConfiguredPref && (selectedRank.hasProviderPref || selectedRank.hasModelPref)
	reasons := make([]string, 0, 3)
	if out.prefInfluenced {
		if selectedRank.hasModelPref {
			reasons = append(reasons, fmt.Sprintf("configured priority selected provider %q (priority %d) model %q (priority %d)", selectedRank.c.Provider, selectedRank.providerRank, selectedRank.c.Alias, selectedRank.modelRank))
		} else {
			reasons = append(reasons, fmt.Sprintf("configured priority selected provider %q (priority %d)", selectedRank.c.Provider, selectedRank.providerRank))
		}
	} else {
		reasons = append(reasons, "selected by deterministic stable ordering")
	}
	// The selection reason explains why the winner won. It is built here,
	// where the ranking knows it, and stays independent of the decision's
	// general reason list: that list may start with a rejected request that
	// says nothing about the route that won instead.
	selection := fmt.Sprintf("selected %q", selected.Alias)
	switch {
	case out.prefInfluenced && selectedRank.hasModelPref:
		selection += fmt.Sprintf(" by configured priority: provider %q (priority %d), model priority %d", selectedRank.c.Provider, selectedRank.providerRank, selectedRank.modelRank)
	case out.prefInfluenced:
		selection += fmt.Sprintf(" by configured provider priority %q (%d)", selectedRank.c.Provider, selectedRank.providerRank)
	default:
		selection += " by deterministic stable ordering"
	}
	if out.perfInfluenced {
		reasons = append(reasons, fmt.Sprintf("performance broke tie among equal-priority candidates for %q", selected.Alias))
		selection += "; performance broke the tie among equal-priority candidates"
	} else if perf.explanation != nil && perf.explanation.Blocked != "" {
		reasons = append(reasons, fmt.Sprintf("performance did not change the route: %s", perf.explanation.Reason))
		if truncated {
			selection += "; the performance evidence was truncated, so the session kept its route"
		}
	}
	if req.Preference != nil {
		prefReason := preferenceReason(req.Preference, selected)
		reasons = append(reasons, prefReason)
		// A satisfied request preference is part of why this route won; an
		// unsatisfied one explains what the request asked for, not the win.
		if preferenceSatisfied(req.Preference, selected) {
			selection += "; " + prefReason
		}
	}
	out.reasons = reasons
	out.selection = selection
	return out
}

// equivalentCandidates are the candidates the configured order does not
// distinguish from the winner: the same provider priority, the same request
// preference rank, and either a different provider or the same model priority.
//
// A candidate the configured order already ranks above or below the winner is
// not part of it: performance never reorders what the operator ordered.
func equivalentCandidates(rankedList []rankedCandidate, winner rankedCandidate) []candidate {
	out := make([]candidate, 0, len(rankedList))
	for _, r := range rankedList {
		if r.providerRank != winner.providerRank || r.prefRank != winner.prefRank {
			continue
		}
		if r.c.Provider == winner.c.Provider && r.modelRank != winner.modelRank {
			continue
		}
		out = append(out, r.c)
	}
	return out
}

// preferenceSatisfied reports whether the request preference picked the
// selected candidate: the named model, or a model of the named provider.
func preferenceSatisfied(pref *RoutePreference, selected candidate) bool {
	if pref == nil {
		return false
	}
	if p := strings.TrimSpace(pref.ModelAlias); p != "" {
		return p == selected.Alias
	}
	if p := strings.TrimSpace(pref.Provider); p != "" {
		return p == selected.Provider
	}
	return false
}

func preferenceReason(pref *RoutePreference, selected candidate) string {
	if pref == nil {
		return "no request preference"
	}
	if p := strings.TrimSpace(pref.ModelAlias); p != "" {
		if p == selected.Alias {
			return fmt.Sprintf("request model preference %q satisfied", p)
		}
		return fmt.Sprintf("request model preference %q not selected; selected %q", p, selected.Alias)
	}
	if p := strings.TrimSpace(pref.Provider); p != "" {
		if p == selected.Provider {
			return fmt.Sprintf("request provider preference %q satisfied", p)
		}
		return fmt.Sprintf("request provider preference %q not selected; selected provider %q", p, selected.Provider)
	}
	return "request preference present"
}

func preferenceRank(pref *RoutePreference, c candidate) int {
	if pref == nil {
		return 2
	}
	if p := strings.TrimSpace(pref.ModelAlias); p != "" && p == c.Alias {
		return 0
	}
	if p := strings.TrimSpace(pref.Provider); p != "" && p == c.Provider {
		return 1
	}
	return 2
}

func (s Selector) configuredPriority(alias string) (ConfiguredPriority, bool) {
	m, ok := s.Catalogue.ModelAliases[alias]
	if !ok {
		return ConfiguredPriority{}, false
	}
	provider := m.Provider()
	rp, ok := s.Catalogue.Routing.Providers[provider]
	if !ok {
		return ConfiguredPriority{}, false
	}
	cp := ConfiguredPriority{Provider: provider, ProviderPriority: rp.Priority}
	if mp, ok := rp.Models[alias]; ok {
		cp.ModelAlias = alias
		mp := mp
		cp.ModelPriority = &mp
	}
	return cp, true
}

func performanceStageNote(expl *PerformanceExplanation) string {
	if expl == nil {
		return "performance preference is off"
	}
	if expl.Influenced {
		return "performance broke the tie among equally preferred candidates"
	}
	return "performance did not override the configured preference: " + expl.Reason
}
