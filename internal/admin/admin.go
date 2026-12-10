package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/settings"
)

// ErrRevisionConflict reports that an operation named a stale expected revision.
var ErrRevisionConflict = errors.New("revision conflict")

// OperatorConfig is the explicit allowlist of operator-owned settings. The
// zero value means "do not change this setting".
type OperatorConfig struct {
	Mode              *string
	LowQuotaThreshold *float64
	ReserveFraction   *float64
	Models            map[string]bool
	Providers         map[string]bool
}

// Revision is one persisted operator revision.
type Revision struct {
	Revision int
	Operator OperatorConfig
}

// Store persists operator revisions in one versioned file. The base config
// stays the source for secrets and every non-operator setting; each revision
// only records the allowlisted operator settings.
type Store struct {
	base      config.Config
	path      string
	mu        sync.Mutex
	revisions []Revision
	current   int
}

// NewStore creates a store. An empty path keeps revisions in memory only.
func NewStore(base config.Config, path string) *Store {
	s := &Store{base: base, path: path}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var file struct {
				Versions []Revision `json:"versions"`
			}
			if json.Unmarshal(data, &file) == nil && len(file.Versions) > 0 {
				s.revisions = file.Versions
				s.current = len(file.Versions) - 1
			}
		}
	}
	if len(s.revisions) == 0 {
		op := operatorFromConfig(base)
		s.revisions = []Revision{{Revision: 0, Operator: op}}
		s.current = 0
	}
	return s
}

func (s *Store) effective() Revision {
	return s.revisions[s.current]
}

func (s *Store) config(rev Revision) config.Config {
	return configFromOperator(s.base, rev.Operator)
}

func operatorFromConfig(c config.Config) OperatorConfig {
	op := OperatorConfig{
		LowQuotaThreshold: &c.Routing.LowQuotaThreshold,
		ReserveFraction:   &c.Routing.ReserveFraction,
		Models:            map[string]bool{},
		Providers:         map[string]bool{},
	}
	if mode := c.Routing.Mode.OrDefault(); mode != "" {
		v := string(mode)
		op.Mode = &v
	}
	for id, m := range c.LiteLLM.ModelAliases {
		op.Models[id] = m.Enabled == nil || *m.Enabled
	}
	for id, p := range c.Providers {
		op.Providers[id] = p.IsEnabled()
	}
	return op
}

func configFromOperator(base config.Config, op OperatorConfig) config.Config {
	c := base
	c.Providers = copyProviderMap(c.Providers)
	c.LiteLLM.ModelAliases = copyModelMap(c.LiteLLM.ModelAliases)
	c.Routing.Providers = copyProviderRoutingMap(c.Routing.Providers)
	if op.Mode != nil {
		c.Routing.Mode = settings.RoutingMode(*op.Mode)
	}
	if op.LowQuotaThreshold != nil {
		c.Routing.LowQuotaThreshold = *op.LowQuotaThreshold
	}
	if op.ReserveFraction != nil {
		c.Routing.ReserveFraction = *op.ReserveFraction
	}
	for id, enabled := range op.Models {
		if m, ok := c.LiteLLM.ModelAliases[id]; ok {
			v := enabled
			m.Enabled = &v
			c.LiteLLM.ModelAliases[id] = m
		}
	}
	for id, enabled := range op.Providers {
		if p, ok := c.Providers[id]; ok {
			v := enabled
			p.Enabled = &v
			c.Providers[id] = p
		}
	}
	return c
}

func copyProviderMap(in map[string]config.Provider) map[string]config.Provider {
	out := make(map[string]config.Provider, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyModelMap(in map[string]config.Model) map[string]config.Model {
	out := make(map[string]config.Model, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyProviderRoutingMap(in map[string]config.ProviderRouting) map[string]config.ProviderRouting {
	out := make(map[string]config.ProviderRouting, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyBoolMap(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (s *Store) applyOperator(current OperatorConfig, patch OperatorConfig) OperatorConfig {
	next := current
	if next.Models == nil {
		next.Models = map[string]bool{}
	} else {
		next.Models = copyBoolMap(next.Models)
	}
	if next.Providers == nil {
		next.Providers = map[string]bool{}
	} else {
		next.Providers = copyBoolMap(next.Providers)
	}
	if patch.Mode != nil {
		next.Mode = patch.Mode
	}
	if patch.LowQuotaThreshold != nil {
		next.LowQuotaThreshold = patch.LowQuotaThreshold
	}
	if patch.ReserveFraction != nil {
		next.ReserveFraction = patch.ReserveFraction
	}
	for id, enabled := range patch.Models {
		if next.Models == nil {
			next.Models = map[string]bool{}
		}
		next.Models[id] = enabled
	}
	for id, enabled := range patch.Providers {
		if next.Providers == nil {
			next.Providers = map[string]bool{}
		}
		next.Providers[id] = enabled
	}
	return next
}

func (s *Store) validateOperator(op OperatorConfig) error {
	knownModels := map[string]bool{}
	for id := range s.base.LiteLLM.ModelAliases {
		knownModels[id] = true
	}
	knownProviders := map[string]bool{}
	for id := range s.base.Providers {
		knownProviders[id] = true
	}
	for id := range op.Models {
		if !knownModels[id] {
			return fmt.Errorf("unknown model alias %q", id)
		}
	}
	for id := range op.Providers {
		if !knownProviders[id] {
			return fmt.Errorf("unknown provider %q", id)
		}
	}
	if op.Mode != nil && !settings.RoutingMode(*op.Mode).Known() {
		return fmt.Errorf("unknown routing mode %q", *op.Mode)
	}
	if op.LowQuotaThreshold != nil && (*op.LowQuotaThreshold <= 0 || *op.LowQuotaThreshold > 1) {
		return fmt.Errorf("routing.low_quota_threshold must be in (0, 1]")
	}
	if op.ReserveFraction != nil && (*op.ReserveFraction < 0 || *op.ReserveFraction > 1) {
		return fmt.Errorf("routing.reserve_fraction must be in [0, 1]")
	}
	return nil
}

func (s *Store) Apply(patch OperatorConfig, expected int) (Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.effective()
	if expected != current.Revision {
		return Revision{}, fmt.Errorf("%w: expected %d, current %d", ErrRevisionConflict, expected, current.Revision)
	}
	next := s.applyOperator(current.Operator, patch)
	if err := s.validateOperator(next); err != nil {
		return Revision{}, err
	}
	cfg := s.config(Revision{Revision: current.Revision, Operator: next})
	if err := cfg.Validate(); err != nil {
		return Revision{}, err
	}
	rev := Revision{Revision: current.Revision + 1, Operator: next}
	updated := make([]Revision, len(s.revisions))
	copy(updated, s.revisions)
	updated = append(updated, rev)
	if s.path != "" {
		if err := s.persist(updated); err != nil {
			return Revision{}, err
		}
	}
	s.revisions = updated
	s.current = rev.Revision
	return rev, nil
}

func (s *Store) Rollback(rev int) (Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev < 0 || rev >= len(s.revisions) {
		return Revision{}, fmt.Errorf("unknown revision %d", rev)
	}
	target := s.revisions[rev]
	next := Revision{Revision: s.current + 1, Operator: target.Operator}
	updated := make([]Revision, len(s.revisions))
	copy(updated, s.revisions)
	updated = append(updated, next)
	if s.path != "" {
		if err := s.persist(updated); err != nil {
			return Revision{}, err
		}
	}
	s.revisions = updated
	s.current = next.Revision
	return next, nil
}

func (s *Store) Audit() []Revision {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Revision, len(s.revisions))
	copy(out, s.revisions)
	return out
}

func (s *Store) persist(revisions []Revision) error {
	file := struct {
		Versions []Revision `json:"versions"`
	}{Versions: revisions}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".quota-router-admin-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// Service is the in-process facade over Store.
type Service struct {
	store *Store
}

// NewService creates a service. An empty path keeps revisions in memory only.
func NewService(base config.Config, path string) *Service {
	return &Service{store: NewStore(base, path)}
}

// ConfigResponse is the redacted effective typed configuration.
type ConfigResponse struct {
	DesiredRevision int               `json:"desired_revision"`
	ActiveRevision  int               `json:"active_revision"`
	RestartRequired bool              `json:"restart_required"`
	Fingerprint     string            `json:"fingerprint"`
	Provenance      map[string]string `json:"provenance"`
	Config          config.Config     `json:"config"`
}

// SchemaResponse names the operator allowlist.
type SchemaResponse struct {
	Settings []string `json:"settings"`
}

// ValidateResponse reports whether a proposed operator config validates.
type ValidateResponse struct {
	Valid  bool     `json:"valid"`
	Errors []string `json:"errors"`
}

// PreviewResponse validates a proposed config without persisting it.
type PreviewResponse struct {
	Valid  bool          `json:"valid"`
	Config config.Config `json:"config"`
	Errors []string      `json:"errors"`
}

// ApplyResponse is the result of a persisted apply.
type ApplyResponse = ConfigResponse

// LiteLLMIntegrationResponse is the read-only LiteLLM integration descriptor.
type LiteLLMIntegrationResponse struct {
	Configured   bool   `json:"configured"`
	DashboardURL string `json:"dashboard_url"`
}

// ProviderResponse is one provider view.
type ProviderResponse struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// ModelResponse is one model view.
type ModelResponse struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// AuditResponse is the revision history.
type AuditResponse struct {
	Revisions []int `json:"revisions"`
}

func (s *Service) Effective() (ConfigResponse, error) {
	rev := s.store.effective()
	return s.responseForRevision(rev)
}

func (s *Service) responseForRevision(rev Revision) (ConfigResponse, error) {
	cfg := s.store.config(rev)
	fingerprint, err := configFingerprint(cfg)
	if err != nil {
		return ConfigResponse{}, err
	}
	return ConfigResponse{
		DesiredRevision: rev.Revision,
		ActiveRevision:  s.store.current,
		RestartRequired: rev.Revision != 0,
		Fingerprint:     fingerprint,
		Provenance:      configProvenance(s.store.base, cfg),
		Config:          cfg,
	}, nil
}

func configProvenance(base, current config.Config) map[string]string {
	out := map[string]string{
		"server":        "base",
		"litellm":       "base",
		"providers":     "base",
		"polling":       "base",
		"routing":       "base",
		"performance":   "base",
		"shadow":        "base",
		"sqlite":        "base",
		"auth":          "base",
		"observability": "base",
	}
	if !reflect.DeepEqual(current.Routing, base.Routing) {
		out["routing"] = "desired"
	}
	if !reflect.DeepEqual(current.LiteLLM.ModelAliases, base.LiteLLM.ModelAliases) {
		out["litellm"] = "desired"
	}
	if !reflect.DeepEqual(current.Providers, base.Providers) {
		out["providers"] = "desired"
	}
	return out
}

func configFingerprint(c config.Config) (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Service) LiteLLMIntegration() LiteLLMIntegrationResponse {
	cfg := s.store.base
	return LiteLLMIntegrationResponse{
		Configured:   cfg.LiteLLM.BaseURL != "",
		DashboardURL: cfg.LiteLLM.DashboardURL,
	}
}

func (s *Service) Schema() SchemaResponse {
	return SchemaResponse{Settings: []string{
		"routing.mode",
		"routing.low_quota_threshold",
		"routing.reserve_fraction",
		"litellm.model_aliases.<id>.enabled",
		"providers.<id>.enabled",
	}}
}

func (s *Service) merged(patch OperatorConfig) (OperatorConfig, error) {
	current := s.store.effective()
	next := s.store.applyOperator(current.Operator, patch)
	if err := s.store.validateOperator(next); err != nil {
		return OperatorConfig{}, err
	}
	cfg := s.store.config(Revision{Revision: current.Revision, Operator: next})
	if err := cfg.Validate(); err != nil {
		return OperatorConfig{}, err
	}
	return next, nil
}

func (s *Service) Validate(patch OperatorConfig) (ValidateResponse, error) {
	if _, err := s.merged(patch); err != nil {
		return ValidateResponse{Valid: false, Errors: []string{err.Error()}}, nil
	}
	return ValidateResponse{Valid: true}, nil
}

func (s *Service) Preview(patch OperatorConfig) (PreviewResponse, error) {
	next, err := s.merged(patch)
	if err != nil {
		return PreviewResponse{Valid: false, Errors: []string{err.Error()}}, nil
	}
	current := s.store.effective()
	cfg := s.store.config(Revision{Revision: current.Revision, Operator: next})
	return PreviewResponse{Valid: true, Config: cfg}, nil
}

func (s *Service) Apply(patch OperatorConfig, expected int) (ApplyResponse, error) {
	rev, err := s.store.Apply(patch, expected)
	if err != nil {
		return ApplyResponse{}, err
	}
	return s.responseForRevision(rev)
}

func (s *Service) Rollback(rev int) (ConfigResponse, error) {
	target, err := s.store.Rollback(rev)
	if err != nil {
		return ConfigResponse{}, err
	}
	return s.responseForRevision(target)
}

func (s *Service) SetProvider(id string, enabled bool, expected int) (ApplyResponse, error) {
	patch := OperatorConfig{Providers: map[string]bool{id: enabled}}
	return s.Apply(patch, expected)
}

func (s *Service) SetModel(id string, enabled bool, expected int) (ApplyResponse, error) {
	patch := OperatorConfig{Models: map[string]bool{id: enabled}}
	return s.Apply(patch, expected)
}

func (s *Service) Audit() AuditResponse {
	revisions := s.store.Audit()
	ids := make([]int, len(revisions))
	for i, rev := range revisions {
		ids[i] = rev.Revision
	}
	return AuditResponse{Revisions: ids}
}
