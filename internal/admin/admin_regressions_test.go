package admin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"errors"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
)

func TestStoreLoadsPersistedRevisions(t *testing.T) {
	base := baseConfigWithProvider()
	path := durablePath(t)
	store, err := NewStore(base, path)
	require.NoError(t, err)
	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)

	loaded, err := NewStore(base, path)
	require.NoError(t, err)
	require.Equal(t, 1, loaded.effective().Revision)
	cfg := loaded.config(loaded.effective())
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.False(t, *p.Enabled)
}

func TestStoreRollbackCreatesMonotonicRevision(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	target, err := store.Rollback(0, 1)
	require.NoError(t, err)
	assert.Equal(t, 2, target.Revision)
	assert.Equal(t, 2, store.effective().Revision)
	cfg := store.config(target)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.True(t, *p.Enabled)
}

func TestRollbackPersistsAndSurvivesRestart(t *testing.T) {
	base := baseConfigWithProvider()
	path := durablePath(t)
	store, err := NewStore(base, path)
	require.NoError(t, err)
	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	_, err = store.Rollback(0, 1)
	require.NoError(t, err)

	loaded, err := NewStore(base, path)
	require.NoError(t, err)
	assert.Equal(t, 2, loaded.effective().Revision)
	active, _, _ := loaded.activeState()
	assert.Equal(t, 2, active)
	cfg := loaded.config(loaded.effective())
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.True(t, *p.Enabled)
}

func TestApplyAfterRollbackUsesUniqueRevision(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	_, err = store.Rollback(0, 1)
	require.NoError(t, err)
	rev, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 2)
	require.NoError(t, err)
	assert.Equal(t, 3, rev.Revision)
	seen := map[int]bool{}
	for _, r := range store.Audit() {
		require.False(t, seen[r.Revision], "duplicate revision %d", r.Revision)
		seen[r.Revision] = true
	}
}

func TestConfigFromOperatorDoesNotMutateBase(t *testing.T) {
	base := baseConfigWithProvider()
	enabled := true
	base.LiteLLM.ModelAliases = map[string]config.Model{
		"m": {
			Model:        "p/m",
			Enabled:      &enabled,
			ContextLimit: 1000,
			Tasks:        []string{"coding"},
			Unavailable: &config.Unavailable{
				Timezone: "UTC",
				Windows:  []config.UnavailableWindow{{Days: []string{"mon"}, Start: "00:00", End: "01:00"}},
			},
		},
	}
	base.Routing.Providers = map[string]config.ProviderRouting{
		"p": {Priority: 1, Models: map[string]int{"m": 1}},
	}
	before, err := json.Marshal(base)
	require.NoError(t, err)

	cfg := configFromOperator(base, OperatorConfig{
		Providers: map[string]bool{"p": false},
		Models:    map[string]bool{"m": false},
	})
	require.NotNil(t, cfg.Providers["p"].Enabled)
	assert.False(t, *cfg.Providers["p"].Enabled)
	require.NotNil(t, cfg.LiteLLM.ModelAliases["m"].Enabled)
	assert.False(t, *cfg.LiteLLM.ModelAliases["m"].Enabled)

	after, err := json.Marshal(base)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after))
}

func TestNewStoreRejectsMalformedRevisionFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte("{bad"), 0o600))
	_, err := NewStore(baseConfigWithProvider(), path)
	require.Error(t, err)
}

func TestNewStoreRejectsUnknownRevisionFileField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := []byte(`{"versions":[{"revision":0,"operator":{}}],"extra":true}`)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	_, err := NewStore(baseConfigWithProvider(), path)
	require.Error(t, err)
}

func TestNewStoreRejectsInvalidPersistedOperator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := []byte(`{"versions":[{"revision":0,"operator":{"providers":{"unknown":false}}}]}`)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	_, err := NewStore(baseConfigWithProvider(), path)
	require.Error(t, err)
}

func TestStoreRollbackRequiresCurrentExpectedRevision(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	_, err := store.Rollback(0, 99)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRevisionConflict))
}

func TestConcurrentApplySameExpectedRevisionCannotBothWin(t *testing.T) {
	base := baseConfigWithProvider()
	store, path := durableStore(t, base)

	const workers = 2
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
		}(i)
	}
	close(start)
	wg.Wait()

	successes, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrRevisionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, conflicts)
	assert.Equal(t, 1, store.effective().Revision)

	loaded, err := NewStore(base, path)
	require.NoError(t, err)
	assert.Equal(t, 1, loaded.effective().Revision)
}

func TestPersistedRevisionFileContainsNoSecrets(t *testing.T) {
	base := baseConfigWithProvider()
	p := base.Providers["p"]
	p.APIKey = config.Secret("sk-live-do-not-persist")
	base.Providers["p"] = p

	store, path := durableStore(t, base)
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "sk-live-do-not-persist")
	assert.NotContains(t, string(data), "api_key")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the revision file must not be group/world readable")
}

func TestConfigResponseJSONUsesSnakeCase(t *testing.T) {
	resp := ConfigResponse{}
	data, err := json.Marshal(resp)
	require.NoError(t, err)
	for _, key := range []string{
		`"desired_revision"`, `"active_revision"`, `"restart_required"`,
		`"crash_durability_confirmed"`, `"fingerprint"`, `"active_fingerprint"`,
		`"provenance"`, `"config"`,
		`"routing"`, `"low_quota_threshold"`, `"reserve_fraction"`,
		`"model_aliases"`, `"api_key_configured"`,
	} {
		assert.Contains(t, string(data), key)
	}
	assert.NotContains(t, string(data), `"DesiredRevision"`)
	assert.NotContains(t, string(data), `"LiteLLM"`)
}

func TestWireDTOsHaveExactSnakeCaseShape(t *testing.T) {
	exact := func(v any, want string) {
		t.Helper()
		data, err := json.Marshal(v)
		require.NoError(t, err)
		assert.JSONEq(t, want, string(data))
	}
	exact(ProviderResponse{ID: "p", Enabled: false}, `{"id":"p","enabled":false}`)
	exact(ModelResponse{ID: "m", Enabled: true}, `{"id":"m","enabled":true}`)
	exact(AuditResponse{Revisions: []int{0, 1}}, `{"revisions":[0,1]}`)
	exact(ValidateResponse{Valid: false, Errors: []string{"bad"}}, `{"valid":false,"errors":["bad"]}`)
	exact(ValidateResponse{Valid: true, Errors: []string{}}, `{"valid":true,"errors":[]}`)
	exact(LiteLLMIntegrationResponse{Configured: true, DashboardURL: "https://litellm.example"},
		`{"configured":true,"dashboard_url":"https://litellm.example"}`)

	data, err := json.Marshal(ConfigResponse{})
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &keys))
	got := make([]string, 0, len(keys))
	for key := range keys {
		got = append(got, key)
	}
	sort.Strings(got)
	assert.Equal(t, []string{
		"active_fingerprint", "active_revision", "config", "crash_durability_confirmed",
		"desired_revision", "fingerprint", "provenance", "restart_required",
	}, got)
}

func TestConfigViewEmitsEmptyArrays(t *testing.T) {
	cfg := config.Default()
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"m": {Model: "p/m", Deployment: "p/m"},
	}
	data, err := json.Marshal(configView(cfg))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"tasks":[]`)
	assert.Contains(t, string(data), `"unknown_quota_opt_in":[]`)
}

func TestConfigViewNeverExposesSecretValues(t *testing.T) {
	base := baseConfigWithProvider()
	p := base.Providers["p"]
	p.APIKey = config.Secret("sk-provider")
	base.Providers["p"] = p
	base.Auth.Token = config.Secret("agent-token")
	base.Admin.Token = config.Secret("admin-token")
	base.LiteLLM.APIKey = config.Secret("litellm-key")

	view := configView(base)
	data, err := json.Marshal(view)
	require.NoError(t, err)
	for _, secret := range []string{"sk-provider", "agent-token", "admin-token", "litellm-key"} {
		assert.NotContains(t, string(data), secret)
	}
	assert.True(t, view.Providers["p"].APIKeyConfigured)
	assert.True(t, view.LiteLLM.APIKeyConfigured)
	assert.True(t, view.Admin.TokenConfigured)
}

func TestEffectiveConfigReportsActiveRevision(t *testing.T) {
	svc := durableService(t, baseConfigWithProvider())
	resp, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, resp.DesiredRevision, resp.ActiveRevision)
	assert.False(t, resp.RestartRequired)
}

func TestNewStoreRejectsNonMonotonicRevisionFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := []byte(`{"versions":[{"revision":1,"operator":{}}]}`)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	_, err := NewStore(baseConfigWithProvider(), path)
	require.Error(t, err)
}
