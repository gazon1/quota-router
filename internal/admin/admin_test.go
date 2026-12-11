package admin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
)

func baseConfigWithProvider() config.Config {
	c := config.Default()
	c.Providers = map[string]config.Provider{"p": {}}
	return c
}

func durablePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "operator.json")
}

func durableStore(t *testing.T, base config.Config) (*Store, string) {
	t.Helper()
	path := durablePath(t)
	store, err := NewStore(base, path)
	require.NoError(t, err)
	return store, path
}

func durableService(t *testing.T, base config.Config) *Service {
	t.Helper()
	svc, err := NewService(base, durablePath(t))
	require.NoError(t, err)
	return svc
}

func TestStoreApplyProviderToggle(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	rev, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, rev.Revision)
	cfg := store.config(rev)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.False(t, *p.Enabled)
}

func TestMemoryStoreRejectsMutations(t *testing.T) {
	store, err := NewStore(baseConfigWithProvider(), "")
	require.NoError(t, err)
	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.ErrorIs(t, err, ErrPersistenceRequired)
	_, err = store.Rollback(0, 0)
	require.ErrorIs(t, err, ErrPersistenceRequired)
}

func TestStoreApplyRejectsStaleRevision(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 99)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRevisionConflict)
}

func TestStoreRollback(t *testing.T) {
	store, _ := durableStore(t, baseConfigWithProvider())
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	target, err := store.Rollback(0, 1)
	require.NoError(t, err)
	cfg := store.config(target)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.True(t, *p.Enabled)
}

func TestStoreApplyPersistFailureKeepsLastGood(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "operator.json")
	store, err := NewStore(baseConfigWithProvider(), path)
	require.NoError(t, err)
	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.NoError(t, os.Chmod(dir, 0o500))
	defer os.Chmod(dir, 0o700)

	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": true}}, 1)
	require.Error(t, err)
	assert.Equal(t, 1, store.effective().Revision)
	active, _, _ := store.activeState()
	assert.Equal(t, 0, active)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after), "a failed publication must preserve the last known-good file")
}

func TestDirectorySyncFailurePublishesButFlagsUnconfirmedDurability(t *testing.T) {
	base := baseConfigWithProvider()
	store, path := durableStore(t, base)
	svc := &Service{store: store}
	store.syncDir = func(string) error { return errors.New("directory fsync failed") }

	resp, err := svc.SetProvider("p", false, 0)
	require.NoError(t, err, "the renamed file is published even when the directory fsync fails")
	assert.Equal(t, 1, resp.DesiredRevision)
	assert.Equal(t, 0, resp.ActiveRevision)
	assert.True(t, resp.RestartRequired)
	assert.False(t, resp.CrashDurabilityConfirmed)
	assert.False(t, resp.Config.Providers["p"].Enabled)

	loaded, err := NewStore(base, path)
	require.NoError(t, err)
	assert.Equal(t, 1, loaded.effective().Revision, "the published revision is visible to a restart")

	store.syncDir = syncDirectory
	resp, err = svc.SetProvider("p", true, 1)
	require.NoError(t, err)
	assert.Equal(t, 2, resp.DesiredRevision)
	assert.True(t, resp.CrashDurabilityConfirmed, "a later successful directory fsync confirms durability")
}

func TestEffectiveConfigRedactsSecretsAndReportsRestart(t *testing.T) {
	c := baseConfigWithProvider()
	p := c.Providers["p"]
	p.APIKey = config.Secret("sk-secret")
	c.Providers["p"] = p
	svc := durableService(t, c)
	resp, err := svc.Effective()
	require.NoError(t, err)
	data, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "sk-secret")
	assert.NotContains(t, string(data), "sk-")
	assert.False(t, resp.RestartRequired)
	assert.Equal(t, resp.DesiredRevision, resp.ActiveRevision)
}

func TestServiceSetProviderAdvancesRevision(t *testing.T) {
	svc := durableService(t, baseConfigWithProvider())
	resp, err := svc.SetProvider("p", false, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.DesiredRevision)
	assert.Equal(t, 0, resp.ActiveRevision)
	assert.True(t, resp.RestartRequired)
	assert.NotEqual(t, resp.Fingerprint, resp.ActiveFingerprint)
	assert.False(t, resp.Config.Providers["p"].Enabled)
}

func TestLiteLLMIntegrationDescriptor(t *testing.T) {
	svc, err := NewService(config.Default(), "")
	require.NoError(t, err)
	resp := svc.LiteLLMIntegration()
	assert.True(t, resp.Configured)
	assert.Empty(t, resp.DashboardURL)

	cfg := config.Default()
	cfg.LiteLLM.DashboardURL = "https://litellm.example.com"
	svc, err = NewService(cfg, "")
	require.NoError(t, err)
	resp = svc.LiteLLMIntegration()
	assert.Equal(t, "https://litellm.example.com", resp.DashboardURL)
}

func TestPreviewAndValidateDoNotPersistOrChangeRevision(t *testing.T) {
	svc := durableService(t, baseConfigWithProvider())
	before, err := svc.Effective()
	require.NoError(t, err)

	preview, err := svc.Preview(OperatorConfig{Providers: map[string]bool{"p": false}})
	require.NoError(t, err)
	require.True(t, preview.Valid)
	assert.False(t, preview.Config.Providers["p"].Enabled)

	validate, err := svc.Validate(OperatorConfig{Providers: map[string]bool{"p": false}})
	require.NoError(t, err)
	assert.True(t, validate.Valid)

	after, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, before.DesiredRevision, after.DesiredRevision)
	assert.Equal(t, before.Fingerprint, after.Fingerprint)
}

func TestInvalidPatchDoesNotChangeRevision(t *testing.T) {
	svc := durableService(t, baseConfigWithProvider())
	_, err := svc.Apply(OperatorConfig{Providers: map[string]bool{"unknown": false}}, 0)
	require.Error(t, err)
	resp, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, 0, resp.DesiredRevision)
	assert.Equal(t, 0, resp.ActiveRevision)
	assert.False(t, resp.RestartRequired)
}

func TestApplyAfterRestartUsesLoadedRevisionAsActive(t *testing.T) {
	base := baseConfigWithProvider()
	path := durablePath(t)
	store, err := NewStore(base, path)
	require.NoError(t, err)
	_, err = store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)

	restarted, err := NewStore(base, path)
	require.NoError(t, err)
	assert.Equal(t, 1, restarted.effective().Revision)
	active, _, _ := restarted.activeState()
	assert.Equal(t, 1, active)

	svc := &Service{store: restarted}
	resp, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, 1, resp.DesiredRevision)
	assert.Equal(t, 1, resp.ActiveRevision)
	assert.False(t, resp.RestartRequired)
	assert.Equal(t, resp.Fingerprint, resp.ActiveFingerprint)

	_, err = svc.SetProvider("p", true, 1)
	require.NoError(t, err)
	resp, err = svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, 2, resp.DesiredRevision)
	assert.Equal(t, 1, resp.ActiveRevision)
	assert.True(t, resp.RestartRequired)
}

func TestPersistenceRequiredIsReportedNotSilentlyIgnored(t *testing.T) {
	svc, err := NewService(baseConfigWithProvider(), "")
	require.NoError(t, err)
	_, err = svc.SetProvider("p", false, 0)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPersistenceRequired))
}
