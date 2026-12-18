package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const optInCatalogue = `
catalogue:
  aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
    free-coding:
      model: commandcode/stealth/glyph-cluster:free
      deployment: openai/stealth/glyph-cluster:free
routing:
  mode: active
  providers:
    commandcode:
      priority: 1
      models:
        free-coding: 1
    minimax:
      priority: 2
      models:
        fast: 1
`

func TestUnknownQuotaOptInIsEmptyByDefault(t *testing.T) {
	cleanEnv(t)

	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Routing.UnknownQuotaOptIn)
	assert.Empty(t, cfg.RuntimeCatalogue().Routing.UnknownQuotaOptIn)
}

func TestUnknownQuotaOptInAcceptsProviderAndModel(t *testing.T) {
	cleanEnv(t)
	path := writeConfig(t, optInCatalogue+`
  unknown_quota_opt_in:
    - commandcode
    - minimax/MiniMax-M2.7
`)
	t.Setenv(ConfigFileEnv, path)

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"commandcode", "minimax/MiniMax-M2.7"}, cfg.Routing.UnknownQuotaOptIn)
	assert.True(t, cfg.RuntimeCatalogue().Routing.AllowsUnknownQuota("commandcode", "commandcode/stealth/glyph-cluster:free"))
	assert.True(t, cfg.RuntimeCatalogue().Routing.AllowsUnknownQuota("minimax", "minimax/MiniMax-M2.7"))
	assert.False(t, cfg.RuntimeCatalogue().Routing.AllowsUnknownQuota("minimax", "minimax/MiniMax-M3"))
}

func TestUnknownQuotaOptInAcceptsACommaSeparatedEnvironmentValue(t *testing.T) {
	cleanEnv(t)
	path := writeConfig(t, optInCatalogue)
	t.Setenv(ConfigFileEnv, path)
	t.Setenv("QUOTA_ROUTER_ROUTING__UNKNOWN_QUOTA_OPT_IN", "commandcode,minimax/MiniMax-M2.7")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"commandcode", "minimax/MiniMax-M2.7"}, cfg.Routing.UnknownQuotaOptIn)
}

func TestUnknownQuotaOptInRejectsAnUnknownName(t *testing.T) {
	cleanEnv(t)
	path := writeConfig(t, optInCatalogue+`
  unknown_quota_opt_in:
    - commandcodee
`)
	t.Setenv(ConfigFileEnv, path)

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown_quota_opt_in")
	assert.Contains(t, err.Error(), "commandcodee")
}
