package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catalogue builds a Config with one entry per alias, bypassing the loader so a
// filtering case states only the fields it cares about.
func catalogue(models map[string]Model) Config {
	cfg := Default()
	cfg.Catalogue.Aliases = models
	return cfg
}

func TestCandidatesFiltersCapabilitiesAndDisabled(t *testing.T) {
	supported := Capabilities{Streaming: CapabilitySupported, ToolCalling: CapabilitySupported}
	cfg := catalogue(map[string]Model{
		"tools":    {Model: "p/tools", Capabilities: supported, Tasks: []string{"coding"}},
		"streams":  {Model: "p/streams", Capabilities: Capabilities{Streaming: CapabilitySupported}},
		"off":      {Model: "p/off", Enabled: ptr(false), Capabilities: supported, Tasks: []string{"coding"}},
		"unproven": {Model: "p/unproven", Capabilities: Capabilities{ToolCalling: CapabilityUnsupported}, Tasks: []string{"coding"}},
		"silent":   {Model: "p/silent", Tasks: []string{"coding"}},
		"other":    {Model: "q/tools", Capabilities: supported, Tasks: []string{"reasoning"}},
	})

	for _, tt := range []struct {
		name string
		req  Requirements
		want []string
	}{
		{"nothing required", Requirements{}, []string{"other", "silent", "streams", "tools", "unproven"}},
		{"streaming", Requirements{Streaming: true}, []string{"other", "streams", "tools"}},
		{"tool calling", Requirements{ToolCalling: true}, []string{"other", "tools"}},
		// An unverified capability is not a claim, so the model stays out.
		{"unverified is excluded", Requirements{Streaming: true, ToolCalling: true}, []string{"other", "tools"}},
		{"task class", Requirements{Tasks: []string{"coding"}}, []string{"silent", "tools", "unproven"}},
		{"task class and capability", Requirements{ToolCalling: true, Tasks: []string{"reasoning"}}, []string{"other"}},
		{"no match", Requirements{Tasks: []string{"translation"}}, []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.RuntimeCatalogue().Candidates(tt.req), "Candidates(%+v)", tt.req)
		})
	}
}

func TestLoadRejectsInvalidCatalogue(t *testing.T) {
	for _, tt := range []struct{ name, fixture, want string }{
		{"alias with a slash", "catalogue/alias-with-slash.yaml", "catalogue.aliases.a/b must not contain a slash"},
		{"model without a provider", "catalogue/model-without-provider.yaml", "catalogue.aliases.fast.model must be <provider>/<model>"},
		{"empty model name", "catalogue/empty-model-name.yaml", "catalogue.aliases.fast.model must be <provider>/<model>"},
		{"negative context limit", "catalogue/negative-context-limit.yaml", "catalogue.aliases.fast.context_limit must be >= 0"},
		{"unknown capability", "catalogue/unknown-capability.yaml", "catalogue.aliases.fast.capabilities.streaming"},
		{"empty task class", "catalogue/empty-task-class.yaml", "catalogue.aliases.fast.tasks must not contain an empty task class"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(ConfigFileEnv, writeConfig(t, fixture(t, tt.fixture)))

			_, err := Load()
			require.Error(t, err, "expected a rejection naming %q", tt.want)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// A duplicate alias is impossible in a mapping, so the case this covers is the
// same id under two aliases: legal, and each alias must stay its own entry.
func TestLoadAcceptsFullCatalogueEntry(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, fixture(t, "catalogue/full-entry.yaml")))

	cfg, err := Load()
	require.NoError(t, err)
	// The short form still loads, so an existing file did not break.
	fast := cfg.RuntimeCatalogue().ModelAliases["fast"]
	assert.Equal(t, "minimax/MiniMax-M2.7", fast.Model)
	assert.True(t, fast.IsEnabled())
	assert.Equal(t, 0, fast.ContextLimit)
	want := Model{
		Model:        "commandcode/stealth/glyph-cluster:free",
		Deployment:   "commandcode/stealth/glyph-cluster:free",
		Enabled:      ptr(false),
		ContextLimit: 256000,
		Capabilities: Capabilities{
			Streaming:        CapabilitySupported,
			ToolCalling:      CapabilitySupported,
			StructuredOutput: CapabilityUnsupported,
		},
		Tasks: []string{"coding"},
	}
	assert.Equal(t, want, cfg.Catalogue.Aliases["coding"])
	assert.Equal(t, []string{"coding2", "fast"}, cfg.RuntimeCatalogue().Candidates(Requirements{}), "want the enabled aliases only, disabled coding excluded")
}

func ptr[T any](v T) *T { return &v }

// The catalogue is settable through the environment, and the README documents the
// exact variable names: one test asserts the shape rather than trusting it.
func TestLoadEnvSetsCatalogueFields(t *testing.T) {
	cleanEnv(t)
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__MODEL", "minimax/MiniMax-M2.7")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__DEPLOYMENT", "openai/MiniMax-M2.7")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__ENABLED", "false")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__CONTEXT_LIMIT", "262144")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__CAPABILITIES__TOOL_CALLING", "supported")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__TASKS", "coding,reasoning")

	cfg, err := Load()
	require.NoError(t, err)
	want := Model{
		Model:        "minimax/MiniMax-M2.7",
		Deployment:   "openai/MiniMax-M2.7",
		Enabled:      ptr(false),
		ContextLimit: 262144,
		Capabilities: Capabilities{ToolCalling: CapabilitySupported},
		Tasks:        []string{"coding", "reasoning"},
	}
	assert.Equal(t, want, cfg.Catalogue.Aliases["fast"])
}

// A duplicate alias in the file is a configuration with two truths about one
// alias, so it is refused before anything is deployed. The YAML parser reports
// it, and the loader does not pick a winner.
func TestLoadRejectsADuplicateAlias(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
catalogue:
  aliases:
    fast:
      model: minimax/MiniMax-M2.7
    fast:
      model: minimax/MiniMax-M3
`))

	_, err := Load()
	require.Error(t, err)
	assert.ErrorContains(t, err, "already defined")
}
