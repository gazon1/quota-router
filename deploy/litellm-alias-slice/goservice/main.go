package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"

	_ "modernc.org/sqlite"
)

const maxBody = 256 << 10

// DecisionDoc is the single handoff contract LiteLLM plugin consumes.
// Go (real selector) is the source of truth; plugin only enforces chosen_deployment.
type DecisionDoc struct {
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	SelectedReason   string    `json:"selected_reason_code,omitempty"`
	NoRouteReason    string    `json:"no_route_reason_code,omitempty"`
	Ticket           string    `json:"ticket,omitempty"`
}

type capabilitySet struct {
	Streaming        string `json:"streaming"`
	ToolCalling      string `json:"tool_calling"`
	StructuredOutput string `json:"structured_output"`
}

type aliasFixture struct {
	Model        string        `json:"model"`
	Capabilities capabilitySet `json:"capabilities"`
	Tasks        []string      `json:"tasks"`
}

type deploymentFixture struct {
	Identity string `json:"identity"` // LiteLLM deployment model name, e.g. "openai/slice-upstream-a"
	Alias    string `json:"alias"`    // routing alias
}

type windowFixture struct {
	Name      string   `json:"name"`
	Limit     *float64 `json:"limit"`
	Remaining *float64 `json:"remaining"`
}

type quotaFixture struct {
	Status     string          `json:"status"` // observed, failed, absent
	ObservedAt *time.Time      `json:"observed_at"`
	Windows    []windowFixture `json:"windows"`
	Reason     string          `json:"reason"`
}

type healthFixture struct {
	Status        string     `json:"status"` // healthy, degraded, unavailable, unknown, absent
	ObservedAt    *time.Time `json:"observed_at"`
	Reason        string     `json:"reason"`
	CooldownUntil *time.Time `json:"cooldown_until"`
}

type providerFixture struct {
	Quota  quotaFixture  `json:"quota"`
	Health healthFixture `json:"health"`
}

type requestFixture struct {
	SessionID        string `json:"session_id"`
	TaskClass        string `json:"task_class"`
	Streaming        bool   `json:"streaming"`
	ToolCalling      bool   `json:"tool_calling"`
	StructuredOutput bool   `json:"structured_output"`
	OverrideAlias    string `json:"override_alias"`
	OverrideProvider string `json:"override_provider"`
	// Candidates are deployment identities in the LiteLLM model group (order matters for tie-break by group order is not used; selector uses catalog order).
	Candidates []string `json:"candidates"`
}

type affinityFixture struct {
	SessionID string     `json:"session_id"`
	Alias     string     `json:"alias"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// Fixture is the full input for one real-selector decision.
// Go computes the decision using routing.Selector (real path) and publishes
// the chosen deployment identity as DecisionDoc.
type Fixture struct {
	Version             int                        `json:"version"`
	MaxAgeSeconds       int                        `json:"max_age_seconds"`
	Now                 *time.Time                 `json:"now"`
	ReserveFraction     float64                    `json:"reserve_fraction"`
	LowQuotaThreshold   float64                    `json:"low_quota_threshold"`
	UnknownQuotaOptIn   []string                   `json:"unknown_quota_opt_in"`
	QuotaMaxAgeSeconds  int                        `json:"quota_max_age_seconds"`
	HealthMaxAgeSeconds int                        `json:"health_max_age_seconds"`
	Aliases             map[string]aliasFixture    `json:"aliases"`
	Deployments         []deploymentFixture        `json:"deployments"`
	Providers           map[string]providerFixture `json:"providers"`
	Request             requestFixture             `json:"request"`
	Affinity            *affinityFixture           `json:"affinity"`
}

type service struct {
	mu        sync.Mutex
	lastVer   int
	state     *DecisionDoc
	decisions map[string]DecisionDoc
	affinity  map[string]routing.Affinity // fallback in-memory (used when no durable store configured)
	st        *store.Store                // optional durable lease store (real session_affinity table)
}

func (s *service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *service) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	doc := s.state
	s.mu.Unlock()
	if doc == nil {
		http.Error(w, "no state set", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

// handleDecision serves the request-scoped handoff. The global /v1/alias/state
// remains diagnostic; the plugin checks a decision id against its session.
func (s *service) handleDecision(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	s.mu.Lock()
	doc, ok := s.decisions[id]
	s.mu.Unlock()
	if id == "" || sessionID == "" || !ok || doc.SessionID != sessionID {
		http.Error(w, "decision not found for this session", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func (s *service) handleDecide(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	defer r.Body.Close()
	var fx Fixture
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fx); err != nil {
		http.Error(w, "invalid fixture: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "request must contain exactly one JSON object", http.StatusBadRequest)
		return
	}
	doc, err := s.decideAndPublish(fx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

// decideAndPublish computes decision via real routing.Selector and publishes it.
func (s *service) getAffinity(sessionID string, now time.Time) (*routing.Affinity, bool) {
	if sessionID == "" {
		return nil, false
	}
	if s.st != nil {
		pin, ok, err := s.st.SessionAffinity(context.Background(), sessionID)
		if err != nil {
			log.Printf("session_affinity read error (fail closed for affinity): %v", err)
			return nil, false
		}
		if ok && pin.ExpiresAt.After(now) {
			return &routing.Affinity{SessionID: pin.SessionID, Alias: pin.Alias, ExpiresAt: pin.ExpiresAt}, true
		}
		return nil, false
	}
	s.mu.Lock()
	a, ok := s.affinity[sessionID]
	s.mu.Unlock()
	if ok && a.ExpiresAt.After(now) {
		return &routing.Affinity{SessionID: a.SessionID, Alias: a.Alias, ExpiresAt: a.ExpiresAt}, true
	}
	return nil, false
}

func (s *service) saveAffinityAt(sessionID, alias string, now, exp time.Time) error {
	if sessionID == "" || alias == "" {
		return nil
	}
	if s.st != nil {
		return s.st.SaveSessionAffinity(context.Background(), store.SessionAffinity{
			SessionID: sessionID,
			Alias:     alias,
			CreatedAt: now,
			UpdatedAt: now,
			ExpiresAt: exp,
		})
	}
	s.mu.Lock()
	s.affinity[sessionID] = routing.Affinity{SessionID: sessionID, Alias: alias, ExpiresAt: exp}
	s.mu.Unlock()
	return nil
}

func (s *service) saveAffinity(sessionID, alias string, now time.Time) error {
	return s.saveAffinityAt(sessionID, alias, now, now.Add(24*time.Hour))
}

func (s *service) deleteAffinity(sessionID string) error {
	if sessionID == "" {
		return nil
	}
	if s.st != nil {
		return s.st.DeleteSessionAffinity(context.Background(), sessionID)
	}
	s.mu.Lock()
	delete(s.affinity, sessionID)
	s.mu.Unlock()
	return nil
}

// buildFromStore loads real selector state from the durable store (PollCycles + affinity).
// This is the production-shaped path: quota/health come from persisted poll cycles, affinity from session_affinity.
func (s *service) buildFromStore(fx Fixture, now time.Time) (settings.Catalogue, routing.SelectState, map[string]string, map[string]string, error) {
	if s.st == nil {
		return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("store_mode requires ALIAS_GO_DB")
	}
	cat := settings.Catalogue{ModelAliases: map[string]settings.Model{}, Routing: settings.Routing{LowQuotaThreshold: fx.LowQuotaThreshold, ReserveFraction: fx.ReserveFraction, UnknownQuotaOptIn: fx.UnknownQuotaOptIn}}
	for alias, entry := range fx.Aliases {
		model := entry.Model
		if model == "" {
			model = alias
		}
		tasks := entry.Tasks
		if len(tasks) == 0 {
			tasks = []string{"routine", "coding", "reasoning"}
		}
		cat.ModelAliases[alias] = settings.Model{Model: model, Capabilities: settings.Capabilities{Streaming: settings.Capability(entry.Capabilities.Streaming), ToolCalling: settings.Capability(entry.Capabilities.ToolCalling), StructuredOutput: settings.Capability(entry.Capabilities.StructuredOutput)}, Tasks: tasks}
	}
	aliasByIdentity := map[string]string{}
	identityByAlias := map[string]string{}
	for _, dep := range fx.Deployments {
		if dep.Identity == "" || dep.Alias == "" {
			return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("deployment needs identity and alias")
		}
		aliasByIdentity[dep.Identity] = dep.Alias
		identityByAlias[dep.Alias] = dep.Identity
	}
	if len(fx.Deployments) == 0 {
		return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("deployments required")
	}
	freshness := 90 * time.Second
	if fx.QuotaMaxAgeSeconds > 0 {
		freshness = time.Duration(fx.QuotaMaxAgeSeconds) * time.Second
	}
	state := routing.SelectState{Now: now, Quota: map[string]quota.Snapshot{}, Health: map[string]quota.ProviderState{}, QuotaMaxAge: freshness, HealthMaxAge: freshness}
	cycles, err := s.st.PollCycles(context.Background())
	if err != nil {
		return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("poll cycles: %w", err)
	}
	for provider, cycle := range cycles {
		state.Quota[provider] = cycleToSnapshot(cycle, now, freshness, fx.LowQuotaThreshold)
		state.Health[provider] = cycleToHealth(cycle)
	}
	return cat, state, aliasByIdentity, identityByAlias, nil
}

func cycleToSnapshot(c store.PollCycle, now time.Time, maxAge time.Duration, lowFraction float64) quota.Snapshot {
	windows := make([]quota.Window, 0, len(c.Snapshot.Windows))
	for _, w := range c.Snapshot.Windows {
		win := quota.Window{Name: w.Window, Limit: w.Limit, Used: w.Used, Remaining: w.Remaining}
		if w.ResetAt != nil {
			win.ResetsAt = *w.ResetAt
		}
		windows = append(windows, win)
	}
	var snap quota.Snapshot
	if c.Snapshot.State == store.QuotaUnknown {
		reason := quota.StaleObservation
		if c.Snapshot.UnknownReason != nil {
			switch *c.Snapshot.UnknownReason {
			case store.ReasonUnsupported:
				reason = quota.UnsupportedNoQuotaAPI
			case store.ReasonFetchFailed:
				reason = quota.TransientFetchFailure
			case store.ReasonStale:
				reason = quota.StaleObservation
			case store.ReasonMalformed:
				reason = quota.MalformedResponse
			case store.ReasonAuth:
				reason = quota.AuthFailure
			case store.ReasonNotObserved:
				reason = quota.NotYetObserved
			default:
				reason = quota.MalformedResponse
			}
		}
		snap = quota.Failed(c.Snapshot.Provider, c.Snapshot.Source, c.Snapshot.ObservedAt, reason)
		if reason == quota.StaleObservation && len(windows) > 0 {
			snap = quota.Observed(c.Snapshot.Provider, c.Snapshot.Source, c.Snapshot.ObservedAt, windows, lowFraction)
			snap.Stale = true
		}
	} else {
		snap = quota.Observed(c.Snapshot.Provider, c.Snapshot.Source, c.Snapshot.ObservedAt, windows, lowFraction)
	}
	// freshness anchored to attempt (real routing path semantics)
	anchor := c.AttemptAt
	switch {
	case anchor.IsZero():
		snap.Stale = true
	case now.Sub(anchor) < 0:
		snap.Stale = true
	case now.Sub(anchor) > maxAge:
		snap.Stale = true
	case !c.Snapshot.ObservedAt.IsZero() && c.Snapshot.ObservedAt.After(now.Add(1*time.Minute)):
		snap.Stale = true
	}
	return snap
}

func cycleToHealth(c store.PollCycle) quota.ProviderState {
	h := c.Health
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
	default:
		if h.Error != "" {
			reason = quota.ReasonServerError
		}
	}
	st := quota.NewProviderState(h.Provider, state, reason, h.ObservedAt)
	if h.CooldownUntil != nil {
		st.CooldownUntil = *h.CooldownUntil
	}
	return st
}

func (s *service) decideAndPublish(fx Fixture) (*DecisionDoc, error) {
	if fx.Version <= 0 {
		return nil, fmt.Errorf("version must be positive")
	}
	if fx.MaxAgeSeconds <= 0 {
		fx.MaxAgeSeconds = 600
	}
	now := time.Now().UTC()
	if fx.Now != nil {
		now = fx.Now.UTC()
	}
	var cat settings.Catalogue
	var selState routing.SelectState
	var aliasByIdentity map[string]string
	var identityByAlias map[string]string
	var err error
	if len(fx.Providers) == 0 && s.st != nil {
		// Real store path: read quota/health from persisted poll cycles (production-shaped).
		cat, selState, aliasByIdentity, identityByAlias, err = s.buildFromStore(fx, now)
	} else {
		cat, selState, aliasByIdentity, identityByAlias, err = build(fx, now)
	}
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if fx.Version < s.lastVer {
		s.mu.Unlock()
		return nil, fmt.Errorf("version must not roll back (have %d got %d)", s.lastVer, fx.Version)
	}
	s.mu.Unlock()
	// Apply pinned affinity from fixture (explicit) or stored lease (real lease state).
	if fx.Affinity != nil && fx.Affinity.SessionID != "" && fx.Affinity.Alias != "" {
		exp := now.Add(24 * time.Hour)
		if fx.Affinity.ExpiresAt != nil {
			exp = fx.Affinity.ExpiresAt.UTC()
		}
		if err := s.saveAffinityAt(fx.Affinity.SessionID, fx.Affinity.Alias, now, exp); err != nil {
			return nil, fmt.Errorf("save affinity: %w", err)
		}
	}
	if fx.Request.SessionID != "" {
		if a, ok := s.getAffinity(fx.Request.SessionID, now); ok {
			// Guard: if the fixture changed the alias mapping such that the pinned alias is
			// no longer a known alias in this catalogue, ignore the stale pin (fail-safe).
			if _, known := cat.ModelAliases[a.Alias]; known {
				selState.Affinity = a
			}
		}
	}

	// Real selector decision.
	selector := routing.Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	req := routing.RouteRequest{
		Version:   routing.RouteRequestVersionV1,
		SessionID: fx.Request.SessionID,
		TaskClass: routing.TaskClass(fx.Request.TaskClass),
		Capabilities: &routing.RequiredCapabilities{
			Streaming:        fx.Request.Streaming,
			ToolCalling:      fx.Request.ToolCalling,
			StructuredOutput: fx.Request.StructuredOutput,
		},
	}
	if req.TaskClass == "" {
		req.TaskClass = routing.TaskRoutine
	}
	if fx.Request.OverrideAlias != "" || fx.Request.OverrideProvider != "" {
		req.Override = &routing.ManualOverride{ModelAlias: fx.Request.OverrideAlias, Provider: fx.Request.OverrideProvider}
	}
	decision := selector.Select(req, selState)

	chosenIdentity := ""
	if decision.SelectedAlias != "" {
		chosenIdentity = identityByAlias[decision.SelectedAlias]
		if chosenIdentity == "" {
			// alias not mapped to a deployment identity in this fixture
			chosenIdentity = ""
		}
		// Pin lease on successful selection (real lease/affinity semantics).
		if fx.Request.SessionID != "" && chosenIdentity != "" {
			if err := s.saveAffinity(fx.Request.SessionID, decision.SelectedAlias, now); err != nil {
				return nil, fmt.Errorf("persist affinity: %w", err)
			}
		}
	}
	_ = aliasByIdentity

	doc := &DecisionDoc{
		Version:          fx.Version,
		ObservedAt:       now,
		MaxAgeSeconds:    fx.MaxAgeSeconds,
		ChosenDeployment: chosenIdentity,
		DecisionID:       decision.DecisionID,
		SessionID:        fx.Request.SessionID,
		SelectedReason:   string(decision.SelectedReasonCode),
		NoRouteReason:    string(decision.NoRouteReasonCode),
	}
	// If selector chose nothing, publish doc with empty chosen_deployment: plugin will fail-closed (chosen not in candidates).
	// But we still publish so plugin sees authoritative "no route" (empty) rather than stale old choice.
	// (empty chosen_deployment will be rejected by plugin as "chosen_not_in_candidates"/no state? plugin load_state requires non-empty.)
	// To keep fail-closed AND contract strict, publish a sentinel that will not match candidates.
	if doc.ChosenDeployment == "" {
		doc.ChosenDeployment = "__no_route__"
	}

	s.mu.Lock()
	s.lastVer = fx.Version
	s.state = doc
	if doc.DecisionID != "" {
		s.decisions[doc.DecisionID] = *doc
	}
	s.mu.Unlock()
	return doc, nil
}

func build(fx Fixture, now time.Time) (settings.Catalogue, routing.SelectState, map[string]string, map[string]string, error) {
	cat := settings.Catalogue{
		ModelAliases: map[string]settings.Model{},
		Routing: settings.Routing{
			LowQuotaThreshold: fx.LowQuotaThreshold,
			ReserveFraction:   fx.ReserveFraction,
			UnknownQuotaOptIn: fx.UnknownQuotaOptIn,
		},
	}
	for alias, entry := range fx.Aliases {
		model := entry.Model
		if model == "" {
			model = alias
		}
		tasks := entry.Tasks
		if len(tasks) == 0 {
			tasks = []string{"routine", "coding", "reasoning"}
		}
		cat.ModelAliases[alias] = settings.Model{
			Model: model,
			Capabilities: settings.Capabilities{
				Streaming:        settings.Capability(entry.Capabilities.Streaming),
				ToolCalling:      settings.Capability(entry.Capabilities.ToolCalling),
				StructuredOutput: settings.Capability(entry.Capabilities.StructuredOutput),
			},
			Tasks: tasks,
		}
	}
	aliasByIdentity := map[string]string{}
	identityByAlias := map[string]string{}
	for _, dep := range fx.Deployments {
		if dep.Identity == "" || dep.Alias == "" {
			return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("deployment needs identity and alias")
		}
		if _, ok := cat.ModelAliases[dep.Alias]; !ok {
			return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("deployment %q references unknown alias %q", dep.Identity, dep.Alias)
		}
		aliasByIdentity[dep.Identity] = dep.Alias
		identityByAlias[dep.Alias] = dep.Identity
	}
	if len(fx.Deployments) == 0 {
		return settings.Catalogue{}, routing.SelectState{}, nil, nil, fmt.Errorf("deployments required")
	}

	state := routing.SelectState{
		Now:          now,
		Quota:        map[string]quota.Snapshot{},
		Health:       map[string]quota.ProviderState{},
		QuotaMaxAge:  time.Duration(fx.QuotaMaxAgeSeconds) * time.Second,
		HealthMaxAge: time.Duration(fx.HealthMaxAgeSeconds) * time.Second,
	}
	if state.QuotaMaxAge <= 0 {
		state.QuotaMaxAge = 10 * time.Minute
	}
	if state.HealthMaxAge <= 0 {
		state.HealthMaxAge = 10 * time.Minute
	}
	for name, provider := range fx.Providers {
		if provider.Quota.Status == "observed" {
			windows := make([]quota.Window, 0, len(provider.Quota.Windows))
			for _, w := range provider.Quota.Windows {
				windows = append(windows, quota.Window{Name: w.Name, Limit: w.Limit, Remaining: w.Remaining})
			}
			observedAt := now
			if provider.Quota.ObservedAt != nil {
				observedAt = provider.Quota.ObservedAt.UTC()
			}
			state.Quota[name] = quota.Observed(name, "fixture", observedAt, windows, fx.LowQuotaThreshold)
		}
		if provider.Quota.Status == "failed" {
			observedAt := now
			if provider.Quota.ObservedAt != nil {
				observedAt = provider.Quota.ObservedAt.UTC()
			}
			state.Quota[name] = quota.Failed(name, "fixture", observedAt, unknownReason(provider.Quota.Reason))
		}
		if provider.Health.Status != "" && provider.Health.Status != "absent" {
			observedAt := now
			if provider.Health.ObservedAt != nil {
				observedAt = provider.Health.ObservedAt.UTC()
			}
			h := quota.NewProviderState(name, healthState(provider.Health.Status), healthReason(provider.Health.Reason), observedAt)
			if provider.Health.CooldownUntil != nil {
				h.CooldownUntil = provider.Health.CooldownUntil.UTC()
			}
			state.Health[name] = h
		}
	}
	return cat, state, aliasByIdentity, identityByAlias, nil
}

func unknownReason(raw string) quota.UnknownReason {
	switch raw {
	case string(quota.UnsupportedNoQuotaAPI):
		return quota.UnsupportedNoQuotaAPI
	case string(quota.TransientFetchFailure):
		return quota.TransientFetchFailure
	case string(quota.StaleObservation):
		return quota.StaleObservation
	case string(quota.MalformedResponse):
		return quota.MalformedResponse
	case string(quota.AuthFailure):
		return quota.AuthFailure
	case string(quota.NotYetObserved):
		return quota.NotYetObserved
	}
	return quota.TransientFetchFailure
}

func healthState(raw string) quota.Health {
	switch raw {
	case "healthy":
		return quota.Healthy
	case "degraded":
		return quota.Degraded
	case "unavailable":
		return quota.Unavailable
	case "unknown":
		return quota.HealthUnknown
	}
	return quota.HealthUnknown
}

func healthReason(raw string) quota.HealthReason {
	switch raw {
	case string(quota.ReasonNone):
		return quota.ReasonNone
	case string(quota.ReasonAuthFailed):
		return quota.ReasonAuthFailed
	case string(quota.ReasonTimeout):
		return quota.ReasonTimeout
	case string(quota.ReasonRateLimited):
		return quota.ReasonRateLimited
	case string(quota.ReasonServerError):
		return quota.ReasonServerError
	case string(quota.ReasonUnreachable):
		return quota.ReasonUnreachable
	case string(quota.ReasonNotProbed):
		return quota.ReasonNotProbed
	}
	return quota.ReasonNone
}

func (s *service) handleRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	defer r.Body.Close()
	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.deleteAffinity(body.SessionID); err != nil {
		http.Error(w, "release affinity: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"released": body.SessionID})
}

func loadFixtureFile(path string) (Fixture, error) {
	var fx Fixture
	b, err := os.ReadFile(path)
	if err != nil {
		return fx, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fx); err != nil {
		return fx, err
	}
	return fx, nil
}

func main() {
	addr := os.Getenv("ALIAS_GO_ADDR")
	if addr == "" {
		addr = "127.0.0.1:18993"
	}
	svc := &service{affinity: map[string]routing.Affinity{}, decisions: map[string]DecisionDoc{}}
	if dbPath := os.Getenv("ALIAS_GO_DB"); dbPath != "" {
		st, err := store.Open(store.Config{Path: dbPath, BusyTimeout: 5 * time.Second}, slog.Default())
		if err != nil {
			log.Fatalf("open sqlite: %v", err)
		}
		defer st.Close()
		if err := st.Migrate(context.Background()); err != nil {
			log.Fatalf("migrate sqlite: %v", err)
		}
		svc.st = st
		log.Printf("alias-slice: durable session_affinity store enabled at %s", dbPath)
	} else {
		log.Printf("alias-slice: no ALIAS_GO_DB set, using in-memory affinity (non-durable)")
	}

	// Optional real-store watch mode: periodically compute decision from real poll cycles
	// (store PollCycles + session_affinity) using real routing.Selector and publish it.
	// This is the harness source: Go owns decision/lease; the plugin reads the
	// decision named by request metadata.
	fixturePath := os.Getenv("ALIAS_GO_FIXTURE")
	watchEvery := 0
	if v := os.Getenv("ALIAS_GO_WATCH_SECONDS"); v != "" {
		fmt.Sscanf(v, "%d", &watchEvery)
	}
	if fixturePath != "" && watchEvery > 0 {
		go func() {
			var ver int
			for {
				fx, err := loadFixtureFile(fixturePath)
				if err != nil {
					log.Printf("watch: load fixture: %v", err)
					time.Sleep(time.Duration(watchEvery) * time.Second)
					continue
				}
				ver++
				fx.Version = ver
				fx.Now = nil // real now
				if _, err := svc.decideAndPublish(fx); err != nil {
					log.Printf("watch: decide/publish: %v", err)
				} else {
					log.Printf("watch: published decision version=%d", ver)
				}
				time.Sleep(time.Duration(watchEvery) * time.Second)
			}
		}()
		log.Printf("alias-slice: watch mode enabled fixture=%s every=%ds (real selector + store poll cycles/affinity)", fixturePath, watchEvery)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", svc.handleHealth)
	mux.HandleFunc("POST /__decide", svc.handleDecide)
	mux.HandleFunc("POST /v1/alias/decide", svc.handleDecide)
	mux.HandleFunc("GET /__state", svc.handleState)
	mux.HandleFunc("GET /v1/alias/state", svc.handleState)
	mux.HandleFunc("GET /v1/alias/decisions/{id}", svc.handleDecision)
	mux.HandleFunc("POST /__release", svc.handleRelease)
	log.Printf("alias-slice go real-selector publisher on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// ensure deterministic import use
var _ = sort.Strings
var _ = strings.TrimSpace
