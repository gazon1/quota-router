package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/budget"
)

// StateReader reads the latest persisted poll cycle per provider — snapshot,
// health and freshness anchor — for the route use case. Reading the cycle as one
// unit keeps a snapshot from being paired with an anchor or a health observation
// from different polling cycles, which is what would let an older snapshot look
// fresh again. Same zero value as an absent cycle: readers fail closed on it.
type StateReader interface {
	PollCycles(ctx context.Context) (map[string]store.PollCycle, error)
	BudgetCounts(ctx context.Context, period budget.Period) (store.BudgetCounts, error)
}

// AffinityStore reads and writes session route pins.
type AffinityStore interface {
	SessionAffinity(ctx context.Context, sessionID string) (store.SessionAffinity, bool, error)
	SaveSessionAffinity(ctx context.Context, a store.SessionAffinity) error
	DeleteSessionAffinity(ctx context.Context, sessionID string) error
}

// DecisionWriter persists routing decisions for audit.
type DecisionWriter interface {
	SaveRoutingDecision(ctx context.Context, r store.RoutingDecisionRecord) error
}

// RouteOutcomeCommitter commits a whole routing outcome - decision, pin,
// hysteresis and alias state - in one transaction. It is optional: without it
// the writes stay separate.
type RouteOutcomeCommitter interface {
	CommitRouteOutcome(ctx context.Context, o store.RouteOutcome) error
}

// Observer receives one routing decision. It is optional: a nil Observer
// records nothing, and the routing path does not depend on it.
type Observer interface {
	// RouteDecision reports one decision. outcome is "selected", "no_route"
	// or "error"; provider and alias are empty when no route was selected.
	RouteDecision(outcome, provider, alias, taskClass string, duration time.Duration)
	// RouteSwitch reports that a session moved from one provider to another.
	RouteSwitch(fromProvider, toProvider string)
}

// RouteService owns the route use case: loading state, selecting a route,
// auditing the decision, and pinning session affinity. It is constructible with
// interfaces so tests can exercise it without HTTP or SQLite.
type RouteService struct {
	cfg       config.Config
	selector  routing.Selector
	state     StateReader
	affinity  AffinityStore
	decisions DecisionWriter
	shadow    *shadowWriter
	sessions  sessionLocks
	// performance reads the performance evidence and the per-session
	// hysteresis state. It is optional: without it the performance preference
	// has no evidence and the configured order decides.
	performance PerformanceStore
	// observer receives one report per decision. Nil records nothing.
	observer Observer
	// shadowSelect evaluates the shadow branch. It is the selector by
	// default. A test replaces it to make the shadow evaluation differ from
	// the live decision, which is the only way to show that the two are kept
	// apart and that the live route never comes from the branch.
	shadowSelect func(req routing.RouteRequest, state routing.SelectState) routing.Decision
	log          *slog.Logger
	// aliasPublisher publishes the latest alias decision doc for LiteLLM plugin consumption (HTTP handoff).
	aliasPublisher *aliasstate.Publisher
	// outcome commits the whole routing outcome atomically when the store
	// supports it. Nil keeps the separate writes.
	outcome RouteOutcomeCommitter
}

// NewRouteService creates a route use-case service.
//
// The routing mode in the configuration is the one mode of the service: it is
// handed to the selector, so every decision is made under it, and it decides
// whether the shadow branch runs at all.
//
// The shadow branch is optional: when the decision writer also persists shadow
// evaluations and the mode is shadow, the shadow branch is available;
// otherwise it stays off.
//
// The shadow evaluations are written by a bounded writer, not by the request:
// the live route never waits for the store.
func NewRouteService(cfg config.Config, selector routing.Selector, state StateReader, affinity AffinityStore, decisions DecisionWriter) *RouteService {
	selector.Mode = cfg.Routing.Mode.OrDefault()
	s := &RouteService{
		cfg:       cfg,
		selector:  selector,
		state:     state,
		affinity:  affinity,
		decisions: decisions,
	}
	if sw, ok := decisions.(ShadowRecorder); ok && s.mode() == settings.RoutingModeShadow {
		s.shadow = newShadowWriter(sw, shadowQueueCapacity)
	}
	return s
}

// mode is the effective routing mode of the service. An unset mode is manual:
// a controller that was never told how to route must not route automatically.
func (s *RouteService) mode() settings.RoutingMode { return s.cfg.Routing.Mode.OrDefault() }

// WithLogger attaches the operational logger. Without one, shadow failures are
// silent: the live route is unaffected either way.
func (s *RouteService) WithLogger(log *slog.Logger) *RouteService {
	s.log = log
	return s
}

// WithPerformance attaches the store the performance preference reads its
// evidence and its hysteresis state from. It is optional: without it the
// preference has no evidence, and the configured order decides.
func (s *RouteService) WithPerformance(store PerformanceStore) *RouteService {
	s.performance = store
	return s
}

// warn reports a non-fatal problem. Without a logger there is nowhere to
// report it, and the operation it belongs to continues either way.
func (s *RouteService) warn(msg string, err error) {
	if s.log == nil {
		return
	}
	s.log.Warn(msg, "error", err)
}

// warnf reports a non-fatal problem with structured details. Without a logger
// there is nowhere to report it, and the operation it belongs to continues
// either way.
func (s *RouteService) warnf(msg string, args ...any) {
	if s.log == nil {
		return
	}
	s.log.Warn(msg, args...)
}

// sessionAffinityTTL is how long a pin outlives its last use. Long enough that a
// working session keeps its model across a pause, short enough that an abandoned
// session stops being pinned without anyone releasing it. It is deliberately not
// configurable yet: nothing has measured a better value.
const sessionAffinityTTL = 24 * time.Hour

// SetObserver attaches an observer to the service. It is optional: without
// one the routing path behaves exactly the same and records nothing.
func (s *RouteService) SetObserver(o Observer) {
	s.observer = o
}

// SetAliasPublisher attaches a publisher for alias decision docs (for LiteLLM alias-slice plugin).
// Optional: nil disables publishing.
func (s *RouteService) SetAliasPublisher(p *aliasstate.Publisher) {
	s.aliasPublisher = p
}

// WithRouteOutcome attaches the transactional committer. It is optional: when
// the store cannot commit the outcome atomically, the separate writes are used.
func (s *RouteService) WithRouteOutcome(c RouteOutcomeCommitter) *RouteService {
	s.outcome = c
	return s
}

// errRoutingStateUnavailable is returned when the state snapshot a decision
// needs could not be obtained. It is a sentinel so the shadow branch can
// record an unavailable evaluation without inspecting error text.
var errRoutingStateUnavailable = errors.New("routing state unavailable")

// Route performs the whole session-routing operation under the session's lock:
// read state, decide, audit the decision, pin the route. It returns the
// decision and a user-safe error message on failure.
func (s *RouteService) Route(ctx context.Context, req routing.RouteRequest) (routing.Decision, error) {
	unlock := s.sessions.lock(req.SessionID)
	decision, state, err := s.decide(ctx, req)
	unlock()
	if err != nil {
		if errors.Is(err, errRoutingStateUnavailable) {
			// No consistent snapshot means no comparable evaluation. The
			// shadow record says so instead of guessing; the live route
			// still fails with the error it fails with without shadow mode.
			s.recordShadowUnavailable(req, "routing state unavailable")
		}
		return routing.Decision{}, err
	}
	// The shadow branch runs after the live lifecycle is complete and outside
	// the session lock: the decision is audited and the pin is written. It
	// re-evaluates the same policy on the same snapshot, on a branch of its
	// own, and cannot change what the agent was told above.
	s.evaluateShadow(req, decision, state)
	return decision, nil
}

// decide runs the live routing lifecycle for one session: read state, decide,
// audit the decision, pin the route. It is the part of the route use case that
// affects live state; everything the shadow branch does happens outside it.
func (s *RouteService) decide(ctx context.Context, req routing.RouteRequest) (routing.Decision, routing.SelectState, error) {
	started := time.Now()
	state, err := s.loadSelectState(ctx, req.SessionID, string(req.TaskClass))
	if err != nil {
		s.observeDecision(req, "error", "", "", time.Since(started))
		return routing.Decision{}, routing.SelectState{}, errRoutingStateUnavailable
	}
	decision := s.selector.Select(req, state)
	if s.outcome != nil {
		// One transaction commits the audit row, the pin, the hysteresis and the
		// alias doc; the alias doc is only installed in memory after that
		// commit, so a failure leaves no half-applied routing state.
		if err := s.commitOutcome(ctx, req, decision, state); err != nil {
			s.observeDecision(req, "error", "", "", time.Since(started))
			return routing.Decision{}, routing.SelectState{}, err
		}
	} else {
		if err := s.persistDecision(ctx, decision, state); err != nil {
			s.observeDecision(req, "error", "", "", time.Since(started))
			return routing.Decision{}, routing.SelectState{}, errors.New("routing decision audit persistence failed")
		}
		// The pin is written after the decision is audited: a decision that cannot be
		// stored is not returned as success, and a route that was never recorded must
		// not persist as the session's. This is a deliberate two-write sequence, not
		// one transaction: the audit log records what was decided, the pin records
		// what will be used, and a failure here leaves a decision that was reported as
		// failed. Every decision with a route writes the pin, including one that just
		// kept it, so the TTL is measured from the last use and an active session does
		// not lose its route while it is still being used.
		if err := s.pinAffinity(ctx, req.SessionID, decision, state.Now); err != nil {
			s.observeDecision(req, "error", "", "", time.Since(started))
			return routing.Decision{}, routing.SelectState{}, errors.New("session affinity could not be stored")
		}
		// The performance hysteresis is separate and best effort here: the
		// preference is soft, so a failed write must not fail a decided request.
		s.savePerformanceState(ctx, req.SessionID, decision)
		if err := s.publishAliasDecisionDoc(ctx, decision, state); err != nil {
			s.observeDecision(req, "error", "", "", time.Since(started))
			return routing.Decision{}, routing.SelectState{}, err
		}
	}
	outcome := "no_route"
	if decision.SelectedAlias != "" {
		outcome = "selected"
	}
	s.observeDecision(req, outcome, decision.SelectedProvider, decision.SelectedAlias, time.Since(started))
	s.observeSwitch(state, decision)
	return decision, state, nil
}

// commitOutcome writes the whole routing outcome in one store transaction and
// installs the alias doc in the publisher only after it commits.
func (s *RouteService) commitOutcome(ctx context.Context, req routing.RouteRequest, decision routing.Decision, state routing.SelectState) error {
	rec, err := s.decisionRecord(decision)
	if err != nil {
		return errors.New("routing decision audit persistence failed")
	}
	rec.AffinityExpiresAt = sessionExpiry(req.SessionID, decision, state.Now)
	outcome := store.RouteOutcome{Decision: rec}
	if req.SessionID != "" && decision.SelectedAlias != "" {
		outcome.Affinity = &store.SessionAffinity{
			SessionID: req.SessionID,
			Alias:     decision.SelectedAlias,
			CreatedAt: state.Now,
			UpdatedAt: state.Now,
			ExpiresAt: state.Now.Add(sessionAffinityTTL),
		}
	}
	outcome.Performance = performanceState(req.SessionID, decision)
	if s.aliasPublisher != nil {
		doc, err := s.aliasDecisionDoc(decision)
		if err != nil {
			return err
		}
		_, err = s.aliasPublisher.PublishWith(ctx, doc, func(d aliasstate.DecisionDoc, canonical string) error {
			outcome.AliasState = canonical
			outcome.AliasUpdatedAt = d.ObservedAt
			return s.outcome.CommitRouteOutcome(ctx, outcome)
		})
		return err
	}
	return s.outcome.CommitRouteOutcome(ctx, outcome)
}

// observeDecision reports one decision to the observer, if there is one.
func (s *RouteService) observeDecision(req routing.RouteRequest, outcome, provider, alias string, d time.Duration) {
	if s.observer == nil {
		return
	}
	s.observer.RouteDecision(outcome, provider, alias, string(req.TaskClass), d)
}

// observeSwitch reports a provider switch: the session was pinned to one
// provider and this decision selected another.
//
// The switch is a provider switch, so the providers are compared and not the
// aliases: two aliases of one provider are not a failover, and counting them
// as one would make a failover dashboard lie about a failover. Keeping the
// same provider is not a switch, and a session that was not pinned yet is not
// one either.
//
// A pin whose alias is no longer in the catalogue names no provider, so there
// is no source to report and no switch to count: an unknown source is not
// counted as one.
func (s *RouteService) observeSwitch(state routing.SelectState, d routing.Decision) {
	if s.observer == nil || state.Affinity == nil || d.SelectedAlias == "" {
		return
	}
	if state.Affinity.Alias == d.SelectedAlias {
		return
	}
	from, ok := s.aliasProvider(state.Affinity.Alias)
	if !ok || from == "" || d.SelectedProvider == "" {
		return
	}
	if from == d.SelectedProvider {
		return
	}
	s.observer.RouteSwitch(from, d.SelectedProvider)
}

// aliasProvider is the provider a catalogue alias belongs to. An alias that is
// not in the catalogue has no provider, and a switch cannot be counted
// without one.
func (s *RouteService) aliasProvider(alias string) (string, bool) {
	m, ok := s.cfg.Catalogue().Model(alias)
	if !ok {
		return "", false
	}
	return m.Provider(), true
}

// Release ends one session's route use: the pin is deleted, so the next decision
// starts from the normal candidate set. Deleting an absent pin is not an error.
//
// The performance hysteresis of the session goes with it: a released session
// leaves no preferred route and no cooldown behind, so a session id that is
// used again inside the retention period starts without an inherited routing
// preference. A release that cannot delete that state is not a release, and it
// says so instead of reporting success. Both deletes are idempotent, so a
// retried release is safe.
func (s *RouteService) Release(ctx context.Context, sessionID string) (store.SessionAffinity, bool, error) {
	if s.affinity == nil {
		return store.SessionAffinity{}, false, errors.New("session affinity store unavailable")
	}
	unlock := s.sessions.lock(sessionID)
	defer unlock()

	pin, ok, err := s.affinity.SessionAffinity(ctx, sessionID)
	if err != nil {
		return store.SessionAffinity{}, false, err
	}
	if err := s.affinity.DeleteSessionAffinity(ctx, sessionID); err != nil {
		return store.SessionAffinity{}, false, err
	}
	if err := s.releasePerformanceState(ctx, sessionID); err != nil {
		return store.SessionAffinity{}, false, err
	}
	return pin, ok, nil
}

// loadSelectState reads what selection needs for one session: the latest poll
// cycle per provider — snapshot, health and freshness anchor — plus that
// session's route pin, if it has a live one, plus the performance evidence and
// the performance hysteresis state. An expired pin is ignored here as
// well as in the selector, so the decision explanation and the stored state
// agree on what the session is pinned to. Expired rows are left for TTL/storage
// cleanup rather than deleted on the read path.
//
// The performance part is optional: without a store, or with the preference
// switched off, the selector gets no evidence and the configured order decides.
func (s *RouteService) loadSelectState(ctx context.Context, sessionID, taskClass string) (routing.SelectState, error) {
	now := time.Now().UTC()
	freshness := staleAfter(s.cfg.Polling.Interval)
	state := routing.SelectState{
		Now:          now,
		Quota:        map[string]quota.Snapshot{},
		Health:       map[string]quota.ProviderState{},
		QuotaMaxAge:  freshness,
		HealthMaxAge: freshness,
	}
	if s.state == nil {
		return routing.SelectState{}, fmt.Errorf("routing state store unavailable")
	}
	cycles, err := s.state.PollCycles(ctx)
	if err != nil {
		return routing.SelectState{}, err
	}
	for provider, c := range cycles {
		state.Quota[provider] = QuotaAt(c.Snapshot, c.AttemptAt, now, freshness, s.cfg.Routing.LowQuotaThreshold)
		state.Health[provider] = providerStateFromStore(c.Health)
	}
	if s.affinity == nil {
		return routing.SelectState{}, fmt.Errorf("routing state store unavailable")
	}
	pin, ok, err := s.affinity.SessionAffinity(ctx, sessionID)
	if err != nil {
		return routing.SelectState{}, err
	}
	if ok && pin.ExpiresAt.After(now) {
		state.Affinity = &routing.Affinity{SessionID: pin.SessionID, Alias: pin.Alias, ExpiresAt: pin.ExpiresAt}
	}
	// Budget state: one consistent snapshot for the whole catalogue.
	policy := s.cfg.BudgetPolicy()
	state.BudgetPolicy = policy
	state.RequestBudgetPolicy = policy
	if policy.Limited() {
		loc, _ := time.LoadLocation(policy.Timezone)
		if loc == nil {
			loc = time.UTC
		}
		period := budget.PeriodAt(now, loc)
		state.BudgetPeriod = period
		state.RequestBudgetPeriod = period
		counts, err := s.state.BudgetCounts(ctx, period)
		if err != nil {
			state.BudgetErr = err
			state.RequestBudgetErr = err
		} else {
			state.BudgetProviderCounts = counts.Providers
			state.BudgetModelCounts = counts.Models
			state.RequestBudgetProviderCounts = counts.Providers
			state.RequestBudgetModelCounts = counts.Models
		}
	} else {
		// Unlimited: leave zero policy; period still useful.
		loc := time.UTC
		if policy.Timezone != "" {
			if l, err := time.LoadLocation(policy.Timezone); err == nil {
				loc = l
			}
		}
		state.BudgetPeriod = budget.PeriodAt(now, loc)
		state.RequestBudgetPeriod = state.BudgetPeriod
	}

	evidence := s.loadPerformance(ctx, sessionID, taskClass, now)
	state.Performance = evidence.Records
	state.PerformanceHysteresis = evidence.Hysteresis
	state.PerformanceTruncated = evidence.Truncated
	return state, nil
}


// budgetCounts reads the budget snapshot from the store when it supports it.
func budgetCounts(ctx context.Context, s *RouteService, period budget.Period) (store.BudgetCounts, error) {
	if st, ok := s.state.(interface {
		BudgetCounts(context.Context, budget.Period) (store.BudgetCounts, error)
	}); ok {
		return st.BudgetCounts(ctx, period)
	}
	// Fallback: if state reader is a *store.Store.
	if st, ok := s.state.(*store.Store); ok {
		return st.BudgetCounts(ctx, period)
	}
	return store.BudgetCounts{}, fmt.Errorf("budget state store unavailable")
}

// QuotaAt maps one persisted quota row onto the actionable domain snapshot at
// now, applying the freshness bound. The bound is anchored to the last poll
// attempt behind the row, not only to the observation: a row written while quota
// was fresh reads as stale once that attempt is past the bound, which is what a
// process crash or a polling stop leaves behind.
//
// The policy is explicit about the four ways a row fails to be actionable:
//
//   - No anchor: no cycle ever committed for the row, so nothing durable backs
//     it. A missing poll state is treated exactly like an expired one.
//   - An anchor in the future: clock skew or a bad write may push an attempt
//     into tomorrow, and such an attempt cannot prove freshness.
//   - An anchor older than the bound: the provider was last asked too long ago.
//   - An observation dated in the future: the provider's clock is ahead of
//     ours, so the observation cannot be believed — not even when the attempt
//     that fetched it is fresh.
//
// This is the one freshness policy: routing and the status endpoint both call
// it, so they cannot disagree about which observation is actionable.
func QuotaAt(snap store.QuotaSnapshot, anchor time.Time, now time.Time, maxAge time.Duration, lowFraction float64) quota.Snapshot {
	q := quotaSnapshotFromStore(snap, lowFraction)
	switch {
	case anchor.IsZero():
		// No durably anchored attempt backs the row, so no cycle ever committed
		// for it: it must not be actionable.
		q.Stale = true
	case now.Sub(anchor) < 0:
		// A future anchor cannot prove freshness either — clock skew or a bad
		// write may push an attempt into tomorrow — so only a past observation
		// inside the bound is fresh quota.
		q.Stale = true
	case now.Sub(anchor) > maxAge:
		q.Stale = true
	case quota.FutureObservation(snap.ObservedAt, now):
		// The provider dated its observation ahead of us. The attempt is
		// fresh, but the observation it fetched is not believable, so the
		// row stays stale: the cycle is stored, the quota is not usable.
		q.Stale = true
	}
	return q
}

// pinAffinity records the route the session is now on. The write is one upsert
// and the store keeps an existing created_at, so an active session shows when its
// pin started while updated_at and the TTL move with each decision. A decision
// with no route pins nothing: there is no route to keep.
func (s *RouteService) pinAffinity(ctx context.Context, sessionID string, d routing.Decision, now time.Time) error {
	if s.affinity == nil {
		return fmt.Errorf("routing state store unavailable")
	}
	if d.SelectedAlias == "" {
		return nil
	}
	return s.affinity.SaveSessionAffinity(ctx, store.SessionAffinity{
		SessionID: sessionID,
		Alias:     d.SelectedAlias,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now.Add(sessionAffinityTTL),
	})
}

// persistDecision writes the decision and the candidate set it was made from.
// The store writes both in one transaction, so a decision that could not be
// stored completely is not reported as stored.
func (s *RouteService) persistDecision(ctx context.Context, d routing.Decision, state routing.SelectState) error {
	if s.decisions == nil {
		return fmt.Errorf("decision store unavailable")
	}
	rec, err := s.decisionRecord(d)
	if err != nil {
		return err
	}
	// The pin's expiry is the route lease the decision was made under: it says
	// how long the chosen route stays the session's route.
	rec.AffinityExpiresAt = sessionExpiry(d.Request.SessionID, d, state.Now)
	return s.decisions.SaveRoutingDecision(ctx, rec)
}

// decisionRecord maps a decision onto its stored audit record.
func (s *RouteService) decisionRecord(d routing.Decision) (store.RoutingDecisionRecord, error) {
	payload, err := json.Marshal(d)
	if err != nil {
		return store.RoutingDecisionRecord{}, err
	}
	deployment, err := s.selectedDeployment(d)
	if err != nil {
		return store.RoutingDecisionRecord{}, err
	}
	return store.RoutingDecisionRecord{
		DecisionID:    d.DecisionID,
		PolicyVersion: d.PolicyVersion,
		SessionID:     d.Request.SessionID,
		// The task class and whether the route was an explicit override are the
		// route-side facts a consumer of the event contract needs, without
		// parsing the payload JSON.
		TaskClass:          string(d.Request.TaskClass),
		Explicit:           d.OverrideApplied,
		RequestedAlias:     requestedAlias(d.Request),
		RequestedProvider:  requestedProvider(d.Request),
		SelectedAlias:      d.SelectedAlias,
		SelectedProvider:   d.SelectedProvider,
		SelectedDeployment: deployment,
		// The reason of the selected route, not the decision's first reason:
		// a rejected override explains the request, not the route that won.
		SelectedReasonCode: string(d.SelectedReasonCode),
		SelectedReason:     d.SelectedReason,
		Payload:            string(payload),
		CreatedAt:          time.Now().UTC(),
		Candidates:         decisionCandidates(d.Candidates),
	}, nil
}

// sessionExpiry is the pin lease the decision was made under, or nil when there
// is no live pin to expire.
func sessionExpiry(sessionID string, d routing.Decision, now time.Time) *time.Time {
	if sessionID == "" || d.SelectedAlias == "" {
		return nil
	}
	expires := now.Add(sessionAffinityTTL).UTC()
	return &expires
}

// performanceState maps the hysteresis a decision left behind onto its stored
// row, or nil when there is nothing to store.
func performanceState(sessionID string, d routing.Decision) *store.PerformanceSessionState {
	if d.Performance == nil || d.Performance.Hysteresis == nil {
		return nil
	}
	h := d.Performance.Hysteresis
	return &store.PerformanceSessionState{
		SessionID:     sessionID,
		Route:         h.Route,
		SwitchedAt:    h.SwitchedAt,
		CooldownUntil: h.CooldownUntil,
		UpdatedAt:     time.Now().UTC(),
	}
}

// requestedAlias is the alias the request asked for: an override first, then a
// request preference. Empty when the request named neither.
func requestedAlias(req routing.RouteRequest) string {
	if req.Override != nil && strings.TrimSpace(req.Override.ModelAlias) != "" {
		return strings.TrimSpace(req.Override.ModelAlias)
	}
	if req.Preference != nil {
		return strings.TrimSpace(req.Preference.ModelAlias)
	}
	return ""
}

// requestedProvider is the provider the request asked for, empty when it named
// none. An override names it first, like requestedAlias does for the alias: a
// request that asked for a provider through the override asked for it, whether
// or not it also carried a preference.
func requestedProvider(req routing.RouteRequest) string {
	if req.Override != nil && strings.TrimSpace(req.Override.Provider) != "" {
		return strings.TrimSpace(req.Override.Provider)
	}
	if req.Preference == nil {
		return ""
	}
	return strings.TrimSpace(req.Preference.Provider)
}

// decisionCandidates maps the evaluated candidate set onto the stored rows.
func decisionCandidates(cands []routing.CandidateEvaluation) []store.RoutingDecisionCandidate {
	if len(cands) == 0 {
		return nil
	}
	out := make([]store.RoutingDecisionCandidate, 0, len(cands))
	for _, c := range cands {
		out = append(out, store.RoutingDecisionCandidate{
			Ordinal:            c.Ordinal,
			Alias:              c.Alias,
			Provider:           c.Provider,
			Selected:           c.Selected,
			Eligible:           c.Eligible,
			EliminatedStage:    c.EliminatedStage,
			ReasonCode:         string(c.ReasonCode),
			Reason:             c.Reason,
			Transient:          c.Transient,
			QuotaState:         c.QuotaState,
			QuotaUnknownReason: c.QuotaUnknownReason,
			QuotaObservedAt:    c.QuotaObservedAt,
			QuotaResetAt:       c.QuotaResetAt,
			HealthState:        c.HealthState,
			HealthReason:       c.HealthReason,
			HealthObservedAt:   c.HealthObservedAt,
			CooldownUntil:      c.CooldownUntil,
		})
	}
	return out
}

func staleAfter(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 90 * time.Second
	}
	return 3 * interval
}

// QuotaSnapshotFromStore converts a stored quota snapshot for routing/status use.
func QuotaSnapshotFromStore(s store.QuotaSnapshot, lowFraction float64) quota.Snapshot {
	return quotaSnapshotFromStore(s, lowFraction)
}

func quotaSnapshotFromStore(s store.QuotaSnapshot, lowFraction float64) quota.Snapshot {
	windows := make([]quota.Window, 0, len(s.Windows))
	for _, w := range s.Windows {
		win := quota.Window{Name: w.Window, Limit: w.Limit, Used: w.Used, Remaining: w.Remaining}
		if w.ResetAt != nil {
			win.ResetsAt = *w.ResetAt
		}
		windows = append(windows, win)
	}
	if s.State == store.QuotaUnknown {
		reason := quotaUnknownReasonFromStore(s.UnknownReason)
		snap := quota.Failed(s.Provider, s.Source, s.ObservedAt, reason)
		if reason == quota.StaleObservation && len(windows) > 0 {
			snap = quota.Observed(s.Provider, s.Source, s.ObservedAt, windows, lowFraction)
			snap.Stale = true
		}
		return snap
	}
	return quota.Observed(s.Provider, s.Source, s.ObservedAt, windows, lowFraction)
}

func quotaUnknownReasonFromStore(r *store.UnknownReason) quota.UnknownReason {
	if r == nil {
		return quota.MalformedResponse
	}
	switch *r {
	case store.ReasonUnsupported:
		return quota.UnsupportedNoQuotaAPI
	case store.ReasonFetchFailed:
		return quota.TransientFetchFailure
	case store.ReasonStale:
		return quota.StaleObservation
	case store.ReasonMalformed:
		return quota.MalformedResponse
	case store.ReasonAuth:
		return quota.AuthFailure
	case store.ReasonNotObserved:
		return quota.NotYetObserved
	default:
		return quota.MalformedResponse
	}
}

// ProviderStateFromStore converts a stored health record for routing/status use.
func ProviderStateFromStore(h store.HealthRecord) quota.ProviderState {
	return providerStateFromStore(h)
}

func providerStateFromStore(h store.HealthRecord) quota.ProviderState {
	state := quota.Health(strings.ToUpper(string(h.State)))
	reason := quota.ReasonNone
	switch strings.ToUpper(h.Error) {
	case string(quota.ReasonAuthFailed):
		reason = quota.ReasonAuthFailed
	case string(quota.ReasonTimeout):
		reason = quota.ReasonTimeout
	case string(quota.ReasonRateLimited):
		reason = quota.ReasonRateLimited
	case string(quota.ReasonServerError):
		reason = quota.ReasonServerError
	case string(quota.ReasonUnreachable):
		reason = quota.ReasonUnreachable
	case string(quota.ReasonNotProbed):
		reason = quota.ReasonNotProbed
	case "":
		reason = quota.ReasonNone
	default:
		reason = quota.ReasonServerError
	}
	st := quota.NewProviderState(h.Provider, state, reason, h.ObservedAt)
	if h.CooldownUntil != nil {
		st.CooldownUntil = *h.CooldownUntil
	}
	return st
}

// publishAliasDecisionDoc publishes the latest decision as a narrow DecisionDoc
// for the LiteLLM alias-slice plugin (HTTP handoff). This is opt-in via SetAliasPublisher:
// without a publisher it does nothing. With one, a publication failure is
// returned, because the decision would otherwise be reported as success while
// LiteLLM keeps enforcing the previous doc.
func (s *RouteService) publishAliasDecisionDoc(ctx context.Context, d routing.Decision, st routing.SelectState) error {
	if s.aliasPublisher == nil {
		return nil
	}
	doc, err := s.aliasDecisionDoc(d)
	if err != nil {
		return err
	}
	return s.aliasPublisher.Publish(ctx, doc)
}

// aliasDecisionDoc builds the request-scoped handoff document for one decision.
// chosen_deployment is the selected LiteLLM deployment identity
// (litellm_params.model), recorded in the decision's SelectedDeployment. It is
// not the public model ID or the routing alias.
func (s *RouteService) aliasDecisionDoc(d routing.Decision) (aliasstate.DecisionDoc, error) {
	chosen, err := s.selectedDeployment(d)
	if err != nil {
		return aliasstate.DecisionDoc{}, err
	}
	doc := aliasstate.DecisionDoc{
		ObservedAt:       time.Now().UTC(),
		MaxAgeSeconds:    int(staleAfter(s.cfg.Polling.Interval).Seconds()),
		ChosenDeployment: chosen,
		DecisionID:       d.DecisionID,
		SessionID:        d.Request.SessionID,
		SelectedReason:   string(d.SelectedReasonCode),
		NoRouteReason:    string(d.NoRouteReasonCode),
	}
	if doc.MaxAgeSeconds <= 0 {
		doc.MaxAgeSeconds = 600
	}
	if doc.ChosenDeployment == "" {
		doc.ChosenDeployment = "__no_route__"
	}
	return doc, nil
}

// selectedDeployment resolves the deployment identity chosen for one decision.
// RoutingContext.candidate_models is built from litellm_params.model, so the
// catalogue's explicit Deployment field is the identity the request-scoped
// handoff must enforce. It is captured in the decision record at decision time
// so a later catalogue edit cannot change what that request is allowed to use.
func (s *RouteService) selectedDeployment(d routing.Decision) (string, error) {
	if d.SelectedAlias == "" {
		return "", nil
	}
	m, ok := s.cfg.Catalogue().Model(d.SelectedAlias)
	if !ok {
		return "", fmt.Errorf("selected alias %q is not in the catalogue; cannot derive its LiteLLM deployment identity", d.SelectedAlias)
	}
	if m.Deployment == "" {
		return "", fmt.Errorf("model alias %q has no LiteLLM deployment identity; set litellm.model_aliases.%s.deployment", d.SelectedAlias, d.SelectedAlias)
	}
	return m.Deployment, nil
}
