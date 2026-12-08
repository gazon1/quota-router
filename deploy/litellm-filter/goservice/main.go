// Command goservice is the test-only deployment-state publisher for #138.
//
// It publishes the snapshot a LiteLLM routing plugin reads and answers the
// same question with the Go selector, so the two can be compared on the
// pinned image. The state it serves comes from a fixture posted to it; the
// Controller's own publisher does not exist yet.
//
// It is not a production service and is never wired into the shipped
// deployment: it adds no service, no datastore and no dependency.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gazon1/quota-router/internal/deployment"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

const (
	maxBody       = 256 << 10
	defaultListen = "127.0.0.1:18992"
)

// capabilitySet is the tri-state capability claim of one catalogue entry.
type capabilitySet struct {
	Streaming        string `json:"streaming"`
	ToolCalling      string `json:"tool_calling"`
	StructuredOutput string `json:"structured_output"`
}

// aliasFixture is one catalogue entry of the fixture.
type aliasFixture struct {
	Model        string                `json:"model"`
	Capabilities capabilitySet         `json:"capabilities"`
	Tasks        []string              `json:"tasks"`
	Unavailable  *settings.Unavailable `json:"unavailable"`
}

// windowFixture is one reported quota window.
type windowFixture struct {
	Name      string   `json:"name"`
	Limit     *float64 `json:"limit"`
	Remaining *float64 `json:"remaining"`
}

// quotaFixture is the quota observation of one provider.
type quotaFixture struct {
	// Status is observed, failed or absent.
	Status     string          `json:"status"`
	ObservedAt *time.Time      `json:"observed_at"`
	Windows    []windowFixture `json:"windows"`
	// Reason is the unknown reason of a failed observation.
	Reason string `json:"reason"`
}

// healthFixture is the health observation of one provider.
type healthFixture struct {
	// Status is healthy, degraded, unavailable, unknown or absent.
	Status        string     `json:"status"`
	ObservedAt    *time.Time `json:"observed_at"`
	Reason        string     `json:"reason"`
	CooldownUntil *time.Time `json:"cooldown_until"`
}

// providerFixture is the state of one provider. It is per provider because
// that is the shape the Controller's state has today: a provider is polled
// once, for one account.
type providerFixture struct {
	Quota  quotaFixture  `json:"quota"`
	Health healthFixture `json:"health"`
}

// fixture is the whole state of the service.
type fixture struct {
	// Mode is normal, unavailable, corrupt, slow, bad_schema, nonfinite or
	// missing_field.
	Mode          string `json:"mode"`
	ProducerEpoch string `json:"producer_epoch"`
	Version       int    `json:"version"`
	// AllowSameVersion lets the fixture publish another document under a
	// version it already published. It is a broken producer, and the consumer
	// has to refuse it.
	AllowSameVersion    bool                       `json:"allow_same_version"`
	ObservedAt          *time.Time                 `json:"observed_at"`
	ReserveFraction     float64                    `json:"reserve_fraction"`
	LowQuotaThreshold   float64                    `json:"low_quota_threshold"`
	UnknownQuotaOptIn   []string                   `json:"unknown_quota_opt_in"`
	QuotaMaxAgeSeconds  int                        `json:"quota_max_age_seconds"`
	HealthMaxAgeSeconds int                        `json:"health_max_age_seconds"`
	Aliases             map[string]aliasFixture    `json:"aliases"`
	Deployments         []deployment.Deployment    `json:"deployments"`
	Providers           map[string]providerFixture `json:"providers"`
}

// service holds the fixture and the versions it has published.
type service struct {
	mu    sync.RWMutex
	state fixture
	// published is the document of the current state. It is built once and
	// served unchanged until the state changes: a producer publishes a
	// document, it does not publish a new one on every read.
	published   []byte
	lastVersion map[string]int
}

// answer is the oracle's answer to the per-deployment question.
type answer struct {
	Eligible []string          `json:"eligible"`
	Rejected map[string]string `json:"rejected"`
}

func main() {
	addr := os.Getenv("FILTER_GO_ADDR")
	if addr == "" {
		addr = defaultListen
	}
	s := &service{lastVersion: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/deployments/snapshot", s.handleSnapshot)
	mux.HandleFunc("GET /v1/deployments/eligible", s.handleEligible)
	mux.HandleFunc("GET /__state", s.handleState)
	mux.HandleFunc("POST /__state", s.handleSetState)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	log.Printf("deployment filter state service on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// handleSnapshot publishes the state Go owns, in the shape the plugin reads.
func (s *service) handleSnapshot(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	state := s.state
	s.mu.RUnlock()

	switch state.Mode {
	case "unavailable":
		http.Error(w, "deployment state unavailable", http.StatusServiceUnavailable)
		return
	case "corrupt":
		_, _ = w.Write([]byte(`{"version":"broken"`))
		return
	case "slow":
		time.Sleep(2 * time.Second)
	}

	raw, err := s.document()
	if err != nil {
		http.Error(w, "the document cannot be built: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if state.Mode == "bad_schema" {
		// A document of a schema this consumer does not know. It must be
		// refused, not read with the meaning the known schema would give it.
		raw = []byte(replaceFirst(raw, `"snapshot_version":`, `strconv.Itoa(deployment.SnapshotVersion+1)`))
	}
	if state.Mode == "missing_field" {
		// A document without a field the contract requires. The consumer must
		// refuse it: reading it with a default would switch the reserve rule
		// off instead of refusing a broken producer.
		raw = removeField(raw, "reserve_fraction")
	}
	w.Header().Set("Content-Type", "application/json")
	if state.Mode == "nonfinite" {
		// json accepts NaN and Infinity by default, and a bound that is not
		// finite would compare like a real number.
		_, _ = w.Write(injectNaN(raw, "reserve_fraction"))
		return
	}
	_, _ = w.Write(raw)
}

// document returns the published document of the current state, building it
// once and serving it unchanged until the state changes.
func (s *service) document() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published != nil {
		return s.published, nil
	}
	cat, selectState, deployments, err := s.state.build()
	if err != nil {
		return nil, err
	}
	snapshot, err := deployment.Publish(cat, selectState, deployments, s.state.ProducerEpoch, s.state.Version, selectState.Now)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	s.published = raw
	return raw, nil
}

// replaceFirst replaces the value of a named field in a JSON document.
func replaceFirst(raw []byte, field, value string) string {
	needle := `"` + field + `":`
	index := bytes.Index(raw, []byte(needle))
	if index < 0 {
		return string(raw)
	}
	start := index + len(needle)
	end := start
	for end < len(raw) && raw[end] != ',' && raw[end] != '}' {
		end++
	}
	return string(raw[:start]) + value + string(raw[end:])
}

// removeField removes a named field from a JSON document.
func removeField(raw []byte, field string) []byte {
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return raw
	}
	delete(document, field)
	out, err := json.Marshal(document)
	if err != nil {
		return raw
	}
	return out
}

// injectNaN replaces the value of a named field with NaN. It is how the
// fixture publishes a document that json.loads accepts and a consumer must
// refuse.
func injectNaN(raw []byte, field string) []byte {
	needle := []byte(`"` + field + `":`)
	index := bytes.Index(raw, needle)
	if index < 0 {
		return raw
	}
	start := index + len(needle)
	end := start
	for end < len(raw) && raw[end] != ',' && raw[end] != '}' {
		end++
	}
	out := make([]byte, 0, len(raw)+3)
	out = append(out, raw[:start]...)
	out = append(out, "NaN"...)
	out = append(out, raw[end:]...)
	return out
}

// handleEligible answers the per-deployment question with the Go selector
// itself, so the probe compares the plugin against the oracle rather than
// against a second copy of the policy.
func (s *service) handleEligible(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	state := s.state
	s.mu.RUnlock()

	cat, selectState, deployments, err := state.build()
	if err != nil {
		http.Error(w, "state cannot be built: "+err.Error(), http.StatusInternalServerError)
		return
	}
	candidates := queryList(r.URL.Query().Get("candidates"))
	if len(candidates) == 0 {
		http.Error(w, "candidates are required", http.StatusBadRequest)
		return
	}
	req := routing.RouteRequest{
		Version:   routing.RouteRequestVersionV1,
		SessionID: "oracle",
		Capabilities: &routing.RequiredCapabilities{
			Streaming:        queryBool(r, "streaming"),
			ToolCalling:      queryBool(r, "tool_calling"),
			StructuredOutput: queryBool(r, "structured_output"),
		},
		TaskClass: routing.TaskClass(r.URL.Query().Get("task_class")),
	}
	if req.TaskClass == "" {
		req.TaskClass = routing.TaskRoutine
	}
	selected := selectDeployments(cat, selectState, deployments, candidates)
	eligible, rejected, err := deployment.Filter(cat, selectState, selected, req)
	if err != nil {
		http.Error(w, "filter failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	out := answer{Eligible: eligible, Rejected: map[string]string{}}
	for identity, code := range rejected {
		out.Rejected[identity] = string(code)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// selectDeployments keeps the deployments of the group the candidates name,
// in the order the candidates list them. A candidate the fixture does not know
// is left out: the oracle answers about deployments Go knows.
func selectDeployments(cat settings.Catalogue, _ routing.SelectState, deployments []deployment.Deployment, candidates []string) []deployment.Deployment {
	byIdentity := map[string]deployment.Deployment{}
	for _, dep := range deployments {
		byIdentity[dep.Identity] = dep
	}
	out := make([]deployment.Deployment, 0, len(candidates))
	for _, identity := range candidates {
		dep, ok := byIdentity[identity]
		if !ok {
			continue
		}
		if _, known := cat.ModelAliases[dep.Alias]; !known {
			continue
		}
		out = append(out, dep)
	}
	return out
}

func (s *service) handleState(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	state := s.state
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

func (s *service) handleSetState(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	var next fixture
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		http.Error(w, "invalid state: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "request must contain exactly one JSON object", http.StatusBadRequest)
		return
	}
	if err := next.validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if next.Version < s.lastVersion[next.ProducerEpoch] ||
		(next.Version == s.lastVersion[next.ProducerEpoch] && !next.AllowSameVersion) {
		s.mu.Unlock()
		http.Error(w, "snapshot version must increase inside one epoch", http.StatusConflict)
		return
	}
	s.lastVersion[next.ProducerEpoch] = next.Version
	s.state = next
	// A new state is a new document: the published one is rebuilt.
	s.published = nil
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(next)
}

// validate refuses a fixture the service cannot serve, so a broken fixture is
// a rejected request and not a snapshot the plugin would have to survive.
func (f fixture) validate() error {
	if f.Mode == "" {
		f.Mode = "normal"
	}
	switch f.Mode {
	case "normal", "unavailable", "corrupt", "slow", "bad_schema", "nonfinite", "missing_field":
	default:
		return fmt.Errorf("unknown mode %q", f.Mode)
	}
	if f.ProducerEpoch == "" {
		return fmt.Errorf("producer_epoch is required")
	}
	if f.Version <= 0 {
		return fmt.Errorf("version must be positive")
	}
	if f.ReserveFraction < 0 || f.ReserveFraction > 1 {
		return fmt.Errorf("reserve_fraction must be in [0,1]")
	}
	if f.LowQuotaThreshold < 0 || f.LowQuotaThreshold > 1 {
		return fmt.Errorf("low_quota_threshold must be in [0,1]")
	}
	seen := map[string]bool{}
	for _, dep := range f.Deployments {
		if dep.Identity == "" || dep.Alias == "" {
			return fmt.Errorf("a deployment needs an identity and an alias")
		}
		if seen[dep.Identity] {
			return fmt.Errorf("deployment identity %q is not unique", dep.Identity)
		}
		seen[dep.Identity] = true
		if _, ok := f.Aliases[dep.Alias]; !ok {
			return fmt.Errorf("deployment %q names an alias the fixture does not have", dep.Identity)
		}
	}
	for name, provider := range f.Providers {
		if err := provider.Quota.validate(); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
		if err := provider.Health.validate(); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
	}
	return nil
}

func (q quotaFixture) validate() error {
	switch q.Status {
	case "observed", "failed", "absent", "":
		return nil
	}
	return fmt.Errorf("unknown quota status %q", q.Status)
}

func (h healthFixture) validate() error {
	switch h.Status {
	case "healthy", "degraded", "unavailable", "unknown", "absent", "":
		return nil
	}
	return fmt.Errorf("unknown health status %q", h.Status)
}

// build turns the fixture into the catalogue, the runtime state and the
// deployments of the served groups.
func (f fixture) build() (settings.Catalogue, routing.SelectState, []deployment.Deployment, error) {
	now := time.Now().UTC()
	if f.ObservedAt != nil {
		now = f.ObservedAt.UTC()
	}
	cat := settings.Catalogue{
		ModelAliases: map[string]settings.Model{},
		Routing: settings.Routing{
			LowQuotaThreshold: f.LowQuotaThreshold,
			ReserveFraction:   f.ReserveFraction,
			UnknownQuotaOptIn: f.UnknownQuotaOptIn,
		},
	}
	for alias, entry := range f.Aliases {
		model := entry.Model
		if model == "" {
			model = alias
		}
		cat.ModelAliases[alias] = settings.Model{
			Model: model,
			Capabilities: settings.Capabilities{
				Streaming:        settings.Capability(entry.Capabilities.Streaming),
				ToolCalling:      settings.Capability(entry.Capabilities.ToolCalling),
				StructuredOutput: settings.Capability(entry.Capabilities.StructuredOutput),
			},
			Tasks:       entry.Tasks,
			Unavailable: entry.Unavailable,
		}
	}
	state := routing.SelectState{
		Now:          now,
		Quota:        map[string]quota.Snapshot{},
		Health:       map[string]quota.ProviderState{},
		QuotaMaxAge:  time.Duration(f.QuotaMaxAgeSeconds) * time.Second,
		HealthMaxAge: time.Duration(f.HealthMaxAgeSeconds) * time.Second,
	}
	for name, provider := range f.Providers {
		if provider.Quota.Status == "observed" {
			windows := make([]quota.Window, 0, len(provider.Quota.Windows))
			for _, w := range provider.Quota.Windows {
				windows = append(windows, quota.Window{Name: w.Name, Limit: w.Limit, Remaining: w.Remaining})
			}
			observedAt := now
			if provider.Quota.ObservedAt != nil {
				observedAt = provider.Quota.ObservedAt.UTC()
			}
			state.Quota[name] = quota.Observed(name, "fixture", observedAt, windows, f.LowQuotaThreshold)
		}
		if provider.Quota.Status == "failed" {
			observedAt := now
			if provider.Quota.ObservedAt != nil {
				observedAt = provider.Quota.ObservedAt.UTC()
			}
			state.Quota[name] = quota.Failed(name, "fixture", observedAt, unknownReason(provider.Quota.Reason))
		}
		if provider.Health.Status == "absent" || provider.Health.Status == "" {
			continue
		}
		observedAt := now
		if provider.Health.ObservedAt != nil {
			observedAt = provider.Health.ObservedAt.UTC()
		}
		health := quota.NewProviderState(name, healthState(provider.Health.Status), healthReason(provider.Health.Reason), observedAt)
		if provider.Health.CooldownUntil != nil {
			health.CooldownUntil = provider.Health.CooldownUntil.UTC()
		}
		state.Health[name] = health
	}
	return cat, state, f.Deployments, nil
}

// unknownReason maps the fixture's reason onto the closed reason set. A reason
// outside the set becomes the malformed-response reason, never a free text.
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

// queryList reads a comma-separated list, keeping the order it was written in.
func queryList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

// queryBool reads a capability flag. Only an explicit true asks for the
// capability.
func queryBool(r *http.Request, name string) bool {
	value, err := strconv.ParseBool(r.URL.Query().Get(name))
	return err == nil && value
}

func init() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
}
