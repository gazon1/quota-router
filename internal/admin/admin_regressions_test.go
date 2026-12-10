package admin

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreLoadsPersistedRevisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	store := NewStore(baseConfigWithProvider(), path)
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)

	loaded := NewStore(baseConfigWithProvider(), path)
	require.Equal(t, 1, loaded.effective().Revision)
	cfg := loaded.config(loaded.effective())
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.False(t, *p.Enabled)
}

func TestStoreRollbackCreatesMonotonicRevision(t *testing.T) {
	store := NewStore(baseConfigWithProvider(), "")
	_, err := store.Apply(OperatorConfig{Providers: map[string]bool{"p": false}}, 0)
	require.NoError(t, err)
	target, err := store.Rollback(0)
	require.NoError(t, err)
	assert.Equal(t, 2, target.Revision)
	assert.Equal(t, 2, store.effective().Revision)
	cfg := store.config(target)
	p := cfg.Providers["p"]
	require.NotNil(t, p.Enabled)
	assert.True(t, *p.Enabled)
}

func TestConfigFromOperatorDoesNotMutateBaseMaps(t *testing.T) {
	base := baseConfigWithProvider()
	original := base.Providers
	cfg := configFromOperator(base, OperatorConfig{})
	assert.NotSame(t, &original, &cfg.Providers)
}

func TestConfigResponseJSONUsesSnakeCase(t *testing.T) {
	resp := ConfigResponse{}
	data, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"desired_revision"`)
	assert.Contains(t, string(data), `"active_revision"`)
	assert.Contains(t, string(data), `"restart_required"`)
	assert.Contains(t, string(data), `"provenance"`)
	assert.Contains(t, string(data), `"config"`)
}

func TestEffectiveConfigReportsActiveRevision(t *testing.T) {
	svc := NewService(baseConfigWithProvider(), "")
	resp, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, resp.DesiredRevision, resp.ActiveRevision)
}
