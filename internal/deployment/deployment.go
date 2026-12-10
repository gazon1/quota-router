// Package deployment publishes the Controller's authoritative routing state in
// the shape a LiteLLM routing plugin reads, and answers the per-deployment
// eligibility question with the Go selector itself.
//
// The plugin may narrow the deployments of the model group the caller named.
// It may not choose a route: Go keeps the alias selection, the durable lease,
// the quota polling and the freshness semantics. This package is the seam
// between the two: it publishes what Go knows and it answers "may this
// deployment serve this request" with the same code that made the alias
// decision, so the two can never drift apart.
package deployment

import (
	"fmt"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// SnapshotVersion is the version of the published contract. A consumer that
// does not know the version must refuse the snapshot rather than guess.
const SnapshotVersion = 1

// Deployment is one deployment of a model group and the catalogue alias whose
// state governs it.
//
// Identity is the identity LiteLLM exposes to a routing plugin: the provider
// model of the deployment. Two deployments that carry the same identity are
// one candidate to the plugin, so an identity must name one deployment.
type Deployment struct {
	Identity string `json:"identity"`
	Alias    string `json:"alias"`
}

// Snapshot is the published filtering input: the state Go owns, per
// deployment, in the shape the plugin reads.
//
// Every verdict in it was computed by Go. The plugin applies the policy to
// these verdicts; it never re-derives a quota state, a freshness verdict or a
// health verdict of its own.
type Snapshot struct {
	// SnapshotVersion is the version of this contract's schema. It is not the
	// update counter: Version counts the publications inside one producer
	// epoch, this names the shape of the document. A consumer that does not
	// know this version must refuse the snapshot rather than guess what the
	// fields mean.
	SnapshotVersion int `json:"snapshot_version"`
	// ProducerEpoch names the producer instance. A new epoch may restart the
	// version numbering; a retired epoch may not come back.
	ProducerEpoch string `json:"producer_epoch"`
	// Version is the snapshot version inside one producer epoch. It only moves
	// forward.
	Version int `json:"version"`
	// ObservedAt is when Go published the snapshot.
	ObservedAt time.Time `json:"observed_at"`
	// ReserveFraction is the quota fraction reserved for coding and reasoning
	// workloads. It is policy, so the plugin needs it.
	ReserveFraction float64 `json:"reserve_fraction"`
	// LowQuotaThreshold is the remaining-quota fraction at or below which a
	// provider counts as scarce. Go applies it while deriving the quota state.
	LowQuotaThreshold float64 `json:"low_quota_threshold"`
	// QuotaMaxAgeSeconds and HealthMaxAgeSeconds are the freshness bounds Go
	// applied. They are published for the record: the verdicts below already
	// carry the outcome of the freshness check.
	QuotaMaxAgeSeconds  int `json:"quota_max_age_seconds"`
	HealthMaxAgeSeconds int `json:"health_max_age_seconds"`
	// Deployments are the deployments of the served groups, in the order the
	// group lists them.
	Deployments []Published `json:"deployments"`
}

// Published is one deployment's published state.
type Published struct {
	Identity string `json:"identity"`
	Alias    string `json:"alias"`
	Provider string `json:"provider"`
	// Quota is Go's quota verdict for this deployment.
	Quota Quota `json:"quota"`
	// Health is Go's health verdict for this deployment.
	Health Health `json:"health"`
	// Capabilities and Tasks are the catalogue claims about the deployment's
	// model. They are per model, so every deployment of one model carries the
	// same claims.
	Capabilities Capabilities `json:"capabilities"`
	Tasks        []string     `json:"tasks"`
	// Unavailable is the recurring window the model must not receive traffic
	// in. It is published as configuration, because the window is evaluated at
	// the instant of the request, not at the instant of the publication.
	Unavailable *Availability `json:"unavailable,omitempty"`
	// UnknownQuotaOptIn reports that the operator explicitly accepted this
	// provider's unknown subscription quota.
	UnknownQuotaOptIn bool `json:"unknown_quota_opt_in"`
}

// Quota is Go's quota verdict for one deployment.
type Quota struct {
	// State is one of the published quota states: AVAILABLE, LOW_QUOTA,
	// EXHAUSTED, UNKNOWN or NOT_OBSERVED.
	State string `json:"state"`
	// Reason is the closed reason code of an UNKNOWN state. It is empty for a
	// state that was established.
	Reason string `json:"reason,omitempty"`
	// ObservedAt is when the observation was taken.
	ObservedAt time.Time `json:"observed_at"`
	// Windows are the reported quota windows. The plugin needs them for the
	// reserve rule, which compares a remaining fraction against a reserve.
	Windows []Window `json:"windows"`
}

// Window is one reported quota window.
type Window struct {
	Name      string   `json:"name"`
	Limit     *float64 `json:"limit,omitempty"`
	Remaining *float64 `json:"remaining,omitempty"`
}

// Health is Go's health verdict for one deployment.
type Health struct {
	// Verdict is one of the published health verdicts: HEALTHY, DEGRADED,
	// UNAVAILABLE, UNKNOWN, NOT_OBSERVED or STALE. The freshness check is
	// already folded in: STALE means the observation was too old to act on.
	Verdict string `json:"verdict"`
	// Reason is the closed reason code of the observation.
	Reason string `json:"reason,omitempty"`
	// ObservedAt is when the observation was taken.
	ObservedAt time.Time `json:"observed_at"`
	// CooldownUntil excludes the deployment until that instant. It is a policy
	// exclusion, not a health observation.
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// Capabilities are the verified capability claims of a model.
type Capabilities struct {
	Streaming        string `json:"streaming"`
	ToolCalling      string `json:"tool_calling"`
	StructuredOutput string `json:"structured_output"`
}

// Availability is the recurring window a model must not receive traffic in.
type Availability struct {
	Timezone string             `json:"timezone"`
	Windows  []AvailabilitySlot `json:"windows"`
}

// AvailabilitySlot is one recurring weekly interval in local wall-clock time.
type AvailabilitySlot struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

// Published quota and health states. They are the routing states of the quota
// model, spelled out for the wire, plus the states the routing model expresses
// by the absence of an observation.
const (
	QuotaAvailable    = "AVAILABLE"
	QuotaLowQuota     = "LOW_QUOTA"
	QuotaExhausted    = "EXHAUSTED"
	QuotaUnknown      = "UNKNOWN"
	QuotaNotObserved  = "NOT_OBSERVED"
	HealthHealthy     = "HEALTHY"
	HealthDegraded    = "DEGRADED"
	HealthUnavailable = "UNAVAILABLE"
	HealthUnknown     = "UNKNOWN"
	HealthNotObserved = "NOT_OBSERVED"
	HealthStale       = "STALE"
)

// Publish projects the Controller's state onto the deployments of the served
// groups. The result is the filtering input the plugin reads; it carries Go's
// verdicts, not a second copy of the policy.
//
// The state of a deployment is the state of the provider its catalogue entry
// belongs to, so two deployments of one provider carry one verdict. That is
// the shape of the state Go owns today: a provider is polled once, for one
// account. The contract is per deployment so a state that is finer than the
// provider needs no second contract.
func Publish(cat settings.Catalogue, state routing.SelectState, deployments []Deployment, epoch string, version int, now time.Time) (Snapshot, error) {
	if epoch == "" {
		return Snapshot{}, fmt.Errorf("deployment: producer epoch must not be empty")
	}
	if version <= 0 {
		return Snapshot{}, fmt.Errorf("deployment: version must be positive")
	}
	snap := Snapshot{
		SnapshotVersion:     SnapshotVersion,
		ProducerEpoch:       epoch,
		Version:             version,
		ObservedAt:          now.UTC(),
		ReserveFraction:     cat.Routing.ReserveFraction,
		LowQuotaThreshold:   cat.Routing.LowQuotaThreshold,
		QuotaMaxAgeSeconds:  int(state.QuotaMaxAge / time.Second),
		HealthMaxAgeSeconds: int(state.HealthMaxAge / time.Second),
		Deployments:         []Published{},
	}
	for _, dep := range deployments {
		model, ok := cat.ModelAliases[dep.Alias]
		if !ok {
			return Snapshot{}, fmt.Errorf("deployment: alias %q is not in the catalogue", dep.Alias)
		}
		provider := model.Provider()
		if !cat.ProviderEnabled(provider) {
			// A disabled provider is not routable at all. Publishing its stale
			// quota/health state would invite a consumer to treat it as a
			// candidate between observations.
			continue
		}
		quotaSnap, hasQuota := state.Quota[provider]
		healthState, hasHealth := state.Health[provider]
		published := Published{
			Identity:          dep.Identity,
			Alias:             dep.Alias,
			Provider:          provider,
			Quota:             publishQuota(quotaSnap, hasQuota, state.Now, state.QuotaMaxAge),
			Health:            publishHealth(healthState, hasHealth, state.Now, state.HealthMaxAge),
			Tasks:             append([]string{}, model.Tasks...),
			Unavailable:       publishAvailability(model.Unavailable),
			UnknownQuotaOptIn: cat.Routing.AllowsUnknownQuota(provider, model.Model),
		}
		published.Capabilities = Capabilities{
			Streaming:        string(model.Capabilities.Streaming),
			ToolCalling:      string(model.Capabilities.ToolCalling),
			StructuredOutput: string(model.Capabilities.StructuredOutput),
		}
		snap.Deployments = append(snap.Deployments, published)
	}
	return snap, nil
}

// publishQuota turns one provider's quota observation into the verdict the
// plugin reads. The verdict is the routing verdict: the freshness check is
// applied here, in Go, so an observation that cannot be acted on never reaches
// the plugin as a usable one.
func publishQuota(snap quota.Snapshot, ok bool, now time.Time, maxAge time.Duration) Quota {
	if !ok {
		return Quota{State: QuotaNotObserved, Windows: []Window{}}
	}
	state, reason := snap.StateAt(now, maxAge)
	out := Quota{State: string(state), ObservedAt: snap.ObservedAt.UTC(), Windows: []Window{}}
	if reason != "" {
		out.Reason = string(reason)
	}
	for _, w := range snap.Windows {
		out.Windows = append(out.Windows, Window{Name: w.Name, Limit: w.Limit, Remaining: w.Remaining})
	}
	return out
}

// publishHealth turns one provider's health observation into the verdict the
// plugin reads. The freshness check is applied here, so a stale observation is
// STALE and not a health state that would read as a fact about the provider.
func publishHealth(state quota.ProviderState, ok bool, now time.Time, maxAge time.Duration) Health {
	if !ok {
		return Health{Verdict: HealthNotObserved}
	}
	out := Health{ObservedAt: state.ObservedAt.UTC()}
	if r := state.Reason(); r != "" {
		out.Reason = string(r)
	}
	if !state.CooldownUntil.IsZero() {
		until := state.CooldownUntil.UTC()
		out.CooldownUntil = &until
	}
	switch quota.ClassifyHealth(state.ObservedAt, now, maxAge) {
	case quota.HealthNotObserved:
		out.Verdict = HealthNotObserved
	case quota.HealthStale:
		out.Verdict = HealthStale
	default:
		out.Verdict = string(state.Health)
	}
	return out
}

// publishAvailability copies the recurring window of a model, or nothing when
// the model has none.
func publishAvailability(u *settings.Unavailable) *Availability {
	if u == nil || len(u.Windows) == 0 {
		return nil
	}
	out := &Availability{Timezone: u.Timezone, Windows: []AvailabilitySlot{}}
	for _, w := range u.Windows {
		// The days are copied into a non-nil slice: the published document
		// carries a list, never a null, so a consumer that requires the field
		// does not have to guess what a null means.
		out.Windows = append(out.Windows, AvailabilitySlot{Days: append([]string{}, w.Days...), Start: w.Start, End: w.End})
	}
	return out
}

// Result is the outcome of the per-deployment eligibility question.
type Result struct {
	// Eligible reports whether the deployment may serve the request.
	Eligible bool
	// Code is the stable reason code of the elimination. It is empty when the
	// deployment is eligible.
	Code routing.ReasonCode
	// Reason explains the elimination in prose.
	Reason string
}

// Eligible answers whether one deployment may serve req, using the Go
// selector itself: the same catalogue entry, the same state, the same rules.
// The reason code is the selector's, so the plugin and the selector cannot
// disagree about why a deployment was refused.
//
// The selector is asked about one deployment at a time, because the question
// is about a deployment: the alias selection stays with the selector's caller.
func Eligible(cat settings.Catalogue, state routing.SelectState, dep Deployment, req routing.RouteRequest) (Result, error) {
	model, ok := cat.ModelAliases[dep.Alias]
	if !ok {
		return Result{}, fmt.Errorf("deployment: alias %q is not in the catalogue", dep.Alias)
	}
	provider := model.Provider()
	// One catalogue entry, one provider's state: the selector sees exactly what
	// it would see for this deployment inside the full catalogue.
	narrow := settings.Catalogue{
		ModelAliases: map[string]settings.Model{dep.Alias: model},
		Routing:      cat.Routing,
		Performance:  cat.Performance,
		Providers:    cat.Providers,
	}
	narrowState := routing.SelectState{
		Now:          state.Now,
		QuotaMaxAge:  state.QuotaMaxAge,
		HealthMaxAge: state.HealthMaxAge,
		Quota:        map[string]quota.Snapshot{},
		Health:       map[string]quota.ProviderState{},
	}
	if snap, ok := state.Quota[provider]; ok {
		narrowState.Quota[provider] = snap
	}
	if health, ok := state.Health[provider]; ok {
		narrowState.Health[provider] = health
	}
	decision := routing.Selector{Catalogue: narrow, Mode: settings.RoutingModeActive}.Select(req, narrowState)
	if decision.SelectedAlias == dep.Alias {
		return Result{Eligible: true}, nil
	}
	for _, rejected := range decision.Rejected {
		if rejected.Alias == dep.Alias {
			return Result{Code: rejected.Code, Reason: rejected.Reason}, nil
		}
	}
	return Result{}, fmt.Errorf("deployment: the selector refused %q without naming a reason", dep.Alias)
}

// Filter answers the eligibility question for every deployment of a group and
// returns the eligible ones in the order the group lists them.
//
// The order is the group's order: the plugin narrows a candidate list, and a
// narrowed list keeps the order it had. The order carries no policy of its
// own, so it is not a second ranking.
func Filter(cat settings.Catalogue, state routing.SelectState, deployments []Deployment, req routing.RouteRequest) ([]string, map[string]routing.ReasonCode, error) {
	eligible := make([]string, 0, len(deployments))
	rejected := map[string]routing.ReasonCode{}
	for _, dep := range deployments {
		result, err := Eligible(cat, state, dep, req)
		if err != nil {
			return nil, nil, err
		}
		if result.Eligible {
			eligible = append(eligible, dep.Identity)
			continue
		}
		rejected[dep.Identity] = result.Code
	}
	return eligible, rejected, nil
}

// Identities returns the deployment identities of a group in the order the
// group lists them.
func Identities(deployments []Deployment) []string {
	out := make([]string, 0, len(deployments))
	for _, dep := range deployments {
		out = append(out, dep.Identity)
	}
	return out
}
