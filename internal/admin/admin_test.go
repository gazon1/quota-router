package admin

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func baseConfigWithProvider() config.Config {
	c := config.Default()
	c.Providers = map[string]config.Provider{"p": {}}
	return c
}

func TestStoreApplyProviderToggle(t *testing.T) {
	store := NewStore(baseConfigWithProvider(), "")
	rev, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, 1, rev.Revision)
	cfg := store.config(rev)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.False(t, *p.Enabled)
}

func TestStoreApplyRejectsStaleRevision(t *testing.T) {
	store := NewStore(baseConfigWithProvider(), "")
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "revision conflict")
}

func TestStoreRollback(t *testing.T) {
	store := NewStore(baseConfigWithProvider(), "")
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	target, err := store.Rollback(0)
	require.NoError(t, err)
	cfg := store.config(target)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.True(t, *p.Enabled)
}

func TestStoreApplyPersistFailureKeepsLastGood(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "config.json")
	store := NewStore(baseConfigWithProvider(), path)
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.Error(t, err)
	rev := store.effective()
	assert.Equal(t, 0, rev.Revision)
}

func TestEffectiveConfigRedactsSecretsAndReportsRestart(t *testing.T) {
	c := baseConfigWithProvider()
	p := c.Providers["p"]
	p.APIKey = config.Secret("sk-secret")
	c.Providers["p"] = p
	svc := NewService(c, "")
	resp, err := svc.Effective()
	require.NoError(t, err)
	data, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "sk-secret")
	assert.False(t, resp.RestartRequired)

}

func TestServiceSetProviderAdvancesRevision(t *testing.T) {
	svc := NewService(baseConfigWithProvider(), "")
	resp, err := svc.SetProvider("p", false, 0)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 1, resp.DesiredRevision)
	assert.True(t, resp.RestartRequired)
}

func TestLiteLLMIntegrationDescriptor(t *testing.T) {
	svc := NewService(config.Default(), "")
	resp := svc.LiteLLMIntegration()
	assert.True(t, resp.Configured)
	assert.Empty(t, resp.DashboardURL)

	cfg := config.Default()
	cfg.LiteLLM.DashboardURL = "https://litellm.example.com"
	svc = NewService(cfg, "")
	resp = svc.LiteLLMIntegration()
	assert.Equal(t, "https://litellm.example.com", resp.DashboardURL)
}
