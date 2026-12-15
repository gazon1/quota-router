package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/settings"
)

// Without budget configuration the installation has no caps at all, so the
// behaviour is the one from before the budgets existed.
func TestBudgetsDefaultToUnlimited(t *testing.T) {
	cleanEnv(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "UTC", cfg.Budgets.Timezone)

	policy := cfg.BudgetPolicy()
	assert.False(t, policy.Limited())
	assert.Empty(t, policy.Providers)
	assert.Empty(t, policy.Models)
}

func TestBudgetsAreLoaded(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
    free-coding:
      model: commandcode/stealth/glyph-cluster:free
      deployment: openai/stealth/glyph-cluster:free
providers:
  minimax:
    base_url: https://www.minimax.io/v1
budgets:
  timezone: Asia/Yerevan
  providers:
    minimax:
      daily_requests: 100
  models:
    minimax/MiniMax-M2.7:
      daily_requests: 10
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "Asia/Yerevan", cfg.Budgets.Timezone)

	policy := cfg.BudgetPolicy()
	assert.Equal(t, 100, policy.Providers["minimax"])
	assert.Equal(t, 10, policy.Models["minimax/MiniMax-M2.7"])
}

// A cap of zero is a limit: it denies every request. It is not the same as
// an absent cap, which is unlimited.
func TestBudgetOfZeroIsNotUnlimited(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
budgets:
  models:
    minimax/MiniMax-M2.7:
      daily_requests: 0
`))

	cfg, err := Load()
	require.NoError(t, err)
	policy := cfg.BudgetPolicy()
	limit, ok := policy.ModelLimit(catalogueIdentity(t, cfg, "fast"))
	assert.True(t, ok, "a cap of zero must be configured, not absent")
	assert.Equal(t, 0, limit)
}

// A cap that names an identity the installation does not have would never be
// enforced, so it is a startup error.
func TestBudgetForAnUnknownProviderIsRefused(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
budgets:
  providers:
    nosuchprovider:
      daily_requests: 10
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budgets.providers.nosuchprovider")
}

// The keys of budgets.providers are the same canonical provider ids as the
// keys of providers, so the provider id contract applies to them. The
// message names the budget field the operator edits and not the environment
// variable contract, because a budget key is never read from the environment.
func TestBudgetProviderKeyTheContractRefusesIsReportedOnTheBudgetField(t *testing.T) {
	for _, key := range []string{"FooBar", "a_h_b", "foo/bar", "foo bar"} {
		config := "providers:\n" +
			"  minimax:\n" +
			"    base_url: https://www.minimax.io/v1\n" +
			"budgets:\n" +
			"  providers:\n" +
			"    \"" + key + "\":\n" +
			"      daily_requests: 10\n"
		path := writeConfig(t, config)
		cleanEnv(t)
		_, err := load(nil, path)
		require.Error(t, err, "the budget provider key %q must be refused", key)
		assert.Contains(t, err.Error(), "budgets.providers."+key)
		assert.Contains(t, err.Error(), "lowercase letters, digits and hyphens")
		assert.Contains(t, err.Error(), "canonical provider id")
		// The budget key is not a variable of the environment, so the
		// message does not point at one.
		assert.NotContains(t, err.Error(), "addressable from the environment")
		assert.NotContains(t, err.Error(), "environment")
	}
}

// The budget key that the contract accepts is accepted: the rule refuses the
// spellings that are not a canonical provider id, and nothing else. A
// hyphen is a letter of the id, so a provider whose name carries one has a
// budget like every other provider.
func TestBudgetProviderKeyTheContractAcceptsIsAccepted(t *testing.T) {
	for _, key := range []string{"minimax", "commandcode", "foo-bar"} {
		config := "providers:\n" +
			"  " + key + ":\n" +
			"    base_url: https://api.example.test/v1\n" +
			"budgets:\n" +
			"  providers:\n" +
			"    " + key + ":\n" +
			"      daily_requests: 10\n"
		path := writeConfig(t, config)
		cleanEnv(t)
		cfg, err := load(nil, path)
		require.NoError(t, err, "the budget provider key %q must be accepted", key)
		assert.Equal(t, 10, cfg.BudgetPolicy().Providers[key])
	}
}

func TestBudgetForAnUnknownModelIsRefused(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
budgets:
  models:
    minimax/NoSuchModel:
      daily_requests: 10
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budgets.models.minimax/NoSuchModel")
}

// A disabled model keeps its identity, so its cap stays configured and takes
// effect again when the model is enabled. Disabling never deletes a cap.
func TestBudgetForADisabledModelStaysConfigured(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    retired:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
      enabled: false
budgets:
  models:
    minimax/MiniMax-M2.7:
      daily_requests: 10
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 10, cfg.BudgetPolicy().Models["minimax/MiniMax-M2.7"])
}

func TestBudgetModelKeyMustBeAProviderAndAModel(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
budgets:
  models:
    notamodelkey:
      daily_requests: 10
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budgets.models")
}

func TestBudgetLimitMustNotBeNegative(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
budgets:
  models:
    minimax/MiniMax-M2.7:
      daily_requests: -1
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daily_requests")
}

func TestBudgetTimezoneMustBeAnIANAName(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
budgets:
  timezone: Local
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budgets.timezone")
}

// An explicitly empty timezone is a mistake, not the default: the default is
// UTC, and an empty zone names no period at all.
func TestBudgetTimezoneMustNotBeEmpty(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
budgets:
  timezone: ""
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budgets.timezone")
}

// The timezone is a plain setting, so the environment can set it. The model
// keys are not: a model key holds a slash, which an environment variable
// cannot address.
func TestBudgetTimezoneComesFromTheEnvironment(t *testing.T) {
	cleanEnv(t)
	t.Setenv("QUOTA_ROUTER_BUDGETS__TIMEZONE", "Europe/Moscow")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "Europe/Moscow", cfg.Budgets.Timezone)
}

// catalogueIdentity returns the canonical identity of a catalogue alias.
func catalogueIdentity(t *testing.T, cfg Config, alias string) settings.Identity {
	t.Helper()
	entry, ok := cfg.Catalogue().Model(alias)
	require.True(t, ok, "the catalogue has no alias %q", alias)
	return entry.Identity()
}
