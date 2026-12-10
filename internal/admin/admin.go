package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/settings"
)

// ErrRevisionConflict reports that an operation named a stale expected revision.
var ErrRevisionConflict = errors.New("revision conflict")

// ErrPersistenceRequired reports that a mutation was attempted without a
// durable revision path. Memory-only stores are for tests and development;
// the management surface never pretends an in-memory change survives restart.
var ErrPersistenceRequired = errors.New("operator config path is not configured; mutations require durable persistence")

// ErrPersistenceFailed reports that writing the candidate revision failed. The
// current desired revision and the last known-good file are unchanged.
var ErrPersistenceFailed = errors.New("operator config persistence failed")

// OperatorConfig is the explicit allowlist of operator-owned settings. The
// zero value means "do not change this setting".
type OperatorConfig struct {
	Mode              *string         `json:"mode,omitempty"`
	LowQuotaThreshold *float64        `json:"low_quota_threshold,omitempty"`
	ReserveFraction   *float64        `json:"reserve_fraction,omitempty"`
	Models            map[string]bool `json:"models,omitempty"`
	Providers         map[string]bool `json:"providers,omitempty"`
}

// Revision is one persisted operator revision.
type Revision struct {
	Revision int            `json:"revision"`
	Operator OperatorConfig `json:"operator"`
}

// Store persists operator revisions in one versioned file. The base config
// stays the source for secrets and every non-operator setting; each revision
// only records the allowlisted operator settings.
type Store struct {
	base                config.Config
	path                string
	durable             bool
	mu                  sync.Mutex
	revisions           []Revision
	current             int
	active              int
	durabilityConfirmed bool
	syncDir             func(string) error
}

// NewStore creates a store. An empty path keeps revisions in memory only and
// makes mutations fail with ErrPersistenceRequired: a memory-only desired
// revision would not survive restart.
func NewStore(base config.Config, path string) (*Store, error) {
	s := &Store{
		base:                base,
		path:                path,
		durable:             path != "",
		durabilityConfirmed: true,
		syncDir:             syncDirectory,
	}
	if path != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	if len(s.revisions) == 0 {
		op := operatorFromConfig(base)
		s.revisions = []Revision{{Revision: 0, Operator: op}}
		s.current = 0
	}
	// The runtime loaded this revision at startup, so it is also the active
	// one. Mutations move desired ahead of active until the next restart.
	s.active = s.current
	return s, nil
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file struct {
		Versions []Revision `json:"versions"`
	}
	if err := dec.Decode(&file); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("admin revision file %s has trailing content", s.path)
	}
	if len(file.Versions) == 0 {
		return fmt.Errorf("admin revision file %s has no versions", s.path)
	}
	expected := 0
	for _, rev := range file.Versions {
		if rev.Revision != expected {
			return fmt.Errorf("admin revision file has non-monotonic revision %d", rev.Revision)
		}
		if err := s.validateRevision(rev); err != nil {
			return err
		}
		expected++
	}
	s.revisions = file.Versions
	s.current = len(file.Versions) - 1
	s.active = s.current
	return nil
}

func (s *Store) validateRevision(rev Revision) error {
	if err := s.validateOperator(rev.Operator); err != nil {
		return err
	}
	cfg := s.config(Revision{Revision: rev.Revision, Operator: rev.Operator})
	if err := cfg.Validate(); err != nil {
		return err
	}
	return nil
}

func (s *Store) effective() Revision {
	return s.revisions[s.current]
}

// snapshot returns a consistent desired revision and the revision/config the
// runtime actually loaded. It is the only way the service reads mutable store
// state, so a concurrent apply cannot make one response mix two revisions.
func (s *Store) snapshot() (desired Revision, active int, desiredConfig config.Config, activeConfig config.Config, durabilityConfirmed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	desired = copyRevision(s.revisions[s.current])
	active = s.active
	desiredConfig = s.config(desired)
	activeConfig = s.config(s.revisions[active])
	durabilityConfirmed = s.durabilityConfirmed
	return desired, active, desiredConfig, activeConfig, durabilityConfirmed
}

func (s *Store) desiredRevision() Revision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyRevision(s.revisions[s.current])
}

func (s *Store) activeState() (int, config.Config, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, s.config(s.revisions[s.active]), s.durabilityConfirmed
}

func (s *Store) config(rev Revision) config.Config {
	return configFromOperator(s.base, rev.Operator)
}

func operatorFromConfig(c config.Config) OperatorConfig {
	lowQuotaThreshold := c.Routing.LowQuotaThreshold
	reserveFraction := c.Routing.ReserveFraction
	op := OperatorConfig{
		LowQuotaThreshold: &lowQuotaThreshold,
		ReserveFraction:   &reserveFraction,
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
	c := cloneConfig(base)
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
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyOperator(in OperatorConfig) OperatorConfig {
	out := OperatorConfig{
		Models:    copyBoolMap(in.Models),
		Providers: copyBoolMap(in.Providers),
	}
	if in.Mode != nil {
		v := *in.Mode
		out.Mode = &v
	}
	if in.LowQuotaThreshold != nil {
		v := *in.LowQuotaThreshold
		out.LowQuotaThreshold = &v
	}
	if in.ReserveFraction != nil {
		v := *in.ReserveFraction
		out.ReserveFraction = &v
	}
	return out
}

func (s *Store) applyOperator(current OperatorConfig, patch OperatorConfig) OperatorConfig {
	next := copyOperator(current)
	if patch.Mode != nil {
		v := *patch.Mode
		next.Mode = &v
	}
	if patch.LowQuotaThreshold != nil {
		v := *patch.LowQuotaThreshold
		next.LowQuotaThreshold = &v
	}
	if patch.ReserveFraction != nil {
		v := *patch.ReserveFraction
		next.ReserveFraction = &v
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
	if !s.durable {
		return Revision{}, ErrPersistenceRequired
	}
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
	rev := Revision{Revision: current.Revision + 1, Operator: copyOperator(next)}
	updated := make([]Revision, len(s.revisions))
	copy(updated, s.revisions)
	updated = append(updated, rev)
	result := s.persist(updated)
	if !result.published {
		return Revision{}, fmt.Errorf("%w: %v", ErrPersistenceFailed, result.err)
	}
	s.revisions = updated
	s.current = rev.Revision
	s.durabilityConfirmed = result.durabilityConfirmed
	return copyRevision(rev), nil
}

func (s *Store) Rollback(rev int, expected int) (Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.durable {
		return Revision{}, ErrPersistenceRequired
	}
	current := s.effective()
	if expected != current.Revision {
		return Revision{}, fmt.Errorf("%w: expected %d, current %d", ErrRevisionConflict, expected, current.Revision)
	}
	if rev < 0 || rev >= len(s.revisions) {
		return Revision{}, fmt.Errorf("unknown revision %d", rev)
	}
	target := s.revisions[rev]
	next := Revision{Revision: s.current + 1, Operator: copyOperator(target.Operator)}
	updated := make([]Revision, len(s.revisions))
	copy(updated, s.revisions)
	updated = append(updated, next)
	result := s.persist(updated)
	if !result.published {
		return Revision{}, fmt.Errorf("%w: %v", ErrPersistenceFailed, result.err)
	}
	s.revisions = updated
	s.current = next.Revision
	s.durabilityConfirmed = result.durabilityConfirmed
	return copyRevision(next), nil
}

func (s *Store) Audit() []Revision {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Revision, len(s.revisions))
	for i, rev := range s.revisions {
		out[i] = copyRevision(rev)
	}
	return out
}

func copyRevision(rev Revision) Revision {
	return Revision{Revision: rev.Revision, Operator: copyOperator(rev.Operator)}
}

// persistResult distinguishes publication from crash durability. Once rename
// succeeds the new file is visible to readers and to later restarts; a failed
// directory fsync only means that publication may not survive a crash.
type persistResult struct {
	published           bool
	durabilityConfirmed bool
	err                 error
}

func (s *Store) persist(revisions []Revision) persistResult {
	file := struct {
		Versions []Revision `json:"versions"`
	}{Versions: revisions}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return persistResult{err: err}
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return persistResult{err: err}
	}
	tmp, err := os.CreateTemp(dir, ".quota-router-admin-*")
	if err != nil {
		return persistResult{err: err}
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return persistResult{err: err}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return persistResult{err: err}
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return persistResult{err: err}
	}
	if err := tmp.Close(); err != nil {
		return persistResult{err: err}
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return persistResult{err: err}
	}
	syncDir := s.syncDir
	if syncDir == nil {
		syncDir = syncDirectory
	}
	if err := syncDir(dir); err != nil {
		return persistResult{published: true, durabilityConfirmed: false}
	}
	return persistResult{published: true, durabilityConfirmed: true}
}

func syncDirectory(dir string) error {
	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := dirFile.Sync(); err != nil {
		dirFile.Close()
		return err
	}
	return dirFile.Close()
}

// Service is the in-process facade over Store.
type Service struct {
	store *Store
}

// NewService creates a service. An empty path keeps revision 0 in memory for
// read-only use; mutations fail with ErrPersistenceRequired.
func NewService(base config.Config, path string) (*Service, error) {
	store, err := NewStore(base, path)
	if err != nil {
		return nil, err
	}
	return &Service{store: store}, nil
}

// ConfigResponse is the redacted effective typed configuration.
type ConfigResponse struct {
	DesiredRevision          int               `json:"desired_revision"`
	ActiveRevision           int               `json:"active_revision"`
	RestartRequired          bool              `json:"restart_required"`
	CrashDurabilityConfirmed bool              `json:"crash_durability_confirmed"`
	Fingerprint              string            `json:"fingerprint"`
	ActiveFingerprint        string            `json:"active_fingerprint"`
	Provenance               map[string]string `json:"provenance"`
	Config                   ConfigView        `json:"config"`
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
	Valid  bool       `json:"valid"`
	Config ConfigView `json:"config"`
	Errors []string   `json:"errors"`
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
	rev, active, _, activeConfig, durabilityConfirmed := s.store.snapshot()
	return s.responseForRevision(rev, active, activeConfig, durabilityConfirmed)
}

// Config returns the desired typed configuration. Startup uses it to apply the
// persisted operator overlay before any runtime service is constructed.
func (s *Service) Config() config.Config {
	_, _, desiredConfig, _, _ := s.store.snapshot()
	return desiredConfig
}

func (s *Service) responseForRevision(rev Revision, active int, activeConfig config.Config, durabilityConfirmed bool) (ConfigResponse, error) {
	cfg := s.store.config(rev)
	fingerprint, err := configFingerprint(cfg)
	if err != nil {
		return ConfigResponse{}, err
	}
	activeFingerprint, err := configFingerprint(activeConfig)
	if err != nil {
		return ConfigResponse{}, err
	}
	return ConfigResponse{
		DesiredRevision:          rev.Revision,
		ActiveRevision:           active,
		RestartRequired:          rev.Revision != active,
		CrashDurabilityConfirmed: durabilityConfirmed,
		Fingerprint:              fingerprint,
		ActiveFingerprint:        activeFingerprint,
		Provenance:               configProvenance(s.store.base, cfg),
		Config:                   configView(cfg),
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
		"observability": "base",
		"admin":         "base",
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
	current := s.store.desiredRevision()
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
	return ValidateResponse{Valid: true, Errors: []string{}}, nil
}

func (s *Service) Preview(patch OperatorConfig) (PreviewResponse, error) {
	next, err := s.merged(patch)
	if err != nil {
		return PreviewResponse{Valid: false, Errors: []string{err.Error()}}, nil
	}
	current := s.store.desiredRevision()
	cfg := s.store.config(Revision{Revision: current.Revision, Operator: next})
	return PreviewResponse{Valid: true, Config: configView(cfg), Errors: []string{}}, nil
}

func (s *Service) Apply(patch OperatorConfig, expected int) (ApplyResponse, error) {
	rev, err := s.store.Apply(patch, expected)
	if err != nil {
		return ApplyResponse{}, err
	}
	active, activeConfig, durabilityConfirmed := s.store.activeState()
	return s.responseForRevision(rev, active, activeConfig, durabilityConfirmed)
}

func (s *Service) Rollback(rev int, expected int) (ConfigResponse, error) {
	target, err := s.store.Rollback(rev, expected)
	if err != nil {
		return ConfigResponse{}, err
	}
	active, activeConfig, durabilityConfirmed := s.store.activeState()
	return s.responseForRevision(target, active, activeConfig, durabilityConfirmed)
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
