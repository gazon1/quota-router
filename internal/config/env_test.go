package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The catalogue entry and the provider the environment declares in most of
// these tests, spelled with the documented _H_ escape.
const (
	envAliasFreeCoding = "QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL=commandcode/stealth/glyph-cluster:free"
	envProviderRank    = "QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__PRIORITY=1"
)

// The name of the variable that carries the credential of a provider is the
// name the loader reads: a hyphen inside the id of a provider is written
// with the escape the loader decodes, so the name addresses the provider the
// operator configured.
func TestTheProviderCredentialNameIsReadByTheLoader(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY", EnvProviderAPIKeyName("commandcode"))
	assert.Equal(t, "QUOTA_ROUTER_PROVIDERS__FOO_H_BAR__API_KEY", EnvProviderAPIKeyName("foo-bar"))

	name := EnvProviderAPIKeyName("foo-bar")
	cfg, err := loadEnvOnly(t, name+"=the-secret")
	require.NoError(t, err)
	assert.Equal(t, "the-secret", string(cfg.Providers["foo-bar"].APIKey))
}

// loadEnv loads the configuration from exactly the given environment
// variables, in the given order, and no configuration file. The environment is
// a parameter, so a test states which variables exist and in which order the
// loader sees them, and the process environment is never touched.
func loadEnvOnly(t *testing.T, vars ...string) (Config, error) {
	t.Helper()
	return load(withDeploymentEnv(vars), "")
}

// withDeploymentEnv keeps alias-resolution tests focused on names. The model
// validation requires an explicit deployment identity, so the helper mirrors
// each MODEL variable into DEPLOYMENT unless the test supplied one itself.
// Tests that need to prove the missing-deployment failure call load directly.
func withDeploymentEnv(vars []string) []string {
	out := append([]string(nil), vars...)
	seen := make(map[string]bool, len(vars))
	for _, entry := range vars {
		if key, _, ok := strings.Cut(entry, "="); ok {
			seen[key] = true
		}
	}
	for _, entry := range vars {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasSuffix(key, "__MODEL") || !strings.Contains(key, "QUOTA_ROUTER_LITELLM__MODEL_ALIASES__") {
			continue
		}
		deploymentKey := strings.TrimSuffix(key, "__MODEL") + "__DEPLOYMENT"
		if seen[deploymentKey] {
			continue
		}
		out = append(out, deploymentKey+"="+value)
		seen[deploymentKey] = true
	}
	return out
}

// TestEnvEncoding covers the ways one name segment can address a hyphenated
// alias.
func TestEnvEncoding(t *testing.T) {
	t.Parallel()

	t.Run("literal hyphen", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE-CODING__MODEL=commandcode/stealth/glyph-cluster:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE-CODING=1",
		)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 1}, cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("hyphen escape", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, envAliasFreeCoding, envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=1")
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 1}, cfg.Routing.Providers["commandcode"].Models)
		assert.Contains(t, cfg.LiteLLM.ModelAliases, "free-coding")
	})

	t.Run("case is folded", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__Free_H_Coding__MODEL=commandcode/stealth/glyph-cluster:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__Free_H_Coding=1",
		)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 1}, cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("double underscore nests", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_SERVER__ADDR=:9090")
		require.NoError(t, err)
		assert.Equal(t, ":9090", cfg.Server.Addr)
	})

	t.Run("literal underscore alias", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_CODING__MODEL=commandcode/stealth/glyph-cluster:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING=1",
		)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free_coding": 1}, cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("the escape is reserved", func(t *testing.T) {
		t.Parallel()
		// "_h_" always decodes, so the alias free_h_coding is out of reach
		// from the environment: the name addresses free-coding instead.
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL=commandcode/stealth/glyph-cluster:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=1",
		)
		require.NoError(t, err)
		assert.Contains(t, cfg.LiteLLM.ModelAliases, "free-coding")
		assert.NotContains(t, cfg.LiteLLM.ModelAliases, "free_h_coding")
	})
}

// TestDecodeEnvHyphens covers the escape itself: it is decoded in every
// segment and never touches the nesting delimiter.
func TestDecodeEnvHyphens(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"routing", "providers", "p", "models", "free-coding"},
		decodeEnvHyphens("routing__providers__p__models__free_h_coding"))
	assert.Equal(t, []string{"litellm", "model_aliases", "free-h_coding"},
		decodeEnvHyphens("litellm__model_aliases__free_h_h_coding"))
	assert.Equal(t, []string{"h"}, decodeEnvHyphens("h"))
	assert.Equal(t, []string{"server", "read_header_timeout"},
		decodeEnvHyphens("server__read_header_timeout"))
}

// TestResolveAlias covers which catalogue alias one routing key addresses.
func TestResolveAlias(t *testing.T) {
	t.Parallel()
	known := map[string]bool{"free-coding": true, "free_coding": true}

	assert.Equal(t, "free-coding", resolveAlias("free-coding", known), "the exact name wins")
	assert.Equal(t, "free_coding", resolveAlias("free_coding", known), "the exact name wins")
	assert.Equal(t, "other", resolveAlias("other", known), "an unknown alias is left alone")
	assert.Equal(t, "free-coding", resolveAlias("free_coding", map[string]bool{"free-coding": true}),
		"an underscore falls back to the hyphenated alias")
}

// TestEnvAliasResolution covers the resolution rules through the loader.
func TestEnvAliasResolution(t *testing.T) {
	t.Parallel()

	t.Run("underscore falls back to the hyphenated alias", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, envAliasFreeCoding, envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING=1")
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 1}, cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("the exact alias wins when both forms exist", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL=commandcode/stealth/glyph-cluster:free",
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_CODING__MODEL=commandcode/other:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=2",
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING=1",
		)
		// The underscore key is the alias free_coding, not the hyphenated one:
		// a fallback would address free-coding twice.
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 2, "free_coding": 1},
			cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("an unknown alias reaches validation", func(t *testing.T) {
		t.Parallel()
		_, err := loadEnvOnly(t,
			"QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL=commandcode/stealth/glyph-cluster:free",
			envProviderRank,
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__NOPE=1",
		)
		require.Error(t, err)
		assert.ErrorContains(t, err, `references unknown catalogue alias "nope"`)
	})
}

// TestEnvSourceIsolation covers the rule that the environment is normalized
// and the file is not.
func TestEnvSourceIsolation(t *testing.T) {
	t.Parallel()

	t.Run("a file key stays literal", func(t *testing.T) {
		t.Parallel()
		// The file says free_coding and the catalogue says free-coding. The
		// file key is not rewritten, so validation names the alias that the
		// file does not have.
		_, err := load(nil, writeConfig(t, fixture(t, "routing/literal-underscore-key.yaml")))
		require.Error(t, err)
		assert.ErrorContains(t, err, `references unknown catalogue alias "free_coding"`)
	})

	t.Run("a file alias containing the escape stays literal", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(nil, writeConfig(t, fixture(t, "routing/literal-file-keys.yaml")))
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free_coding": 1, "free_h_coding": 2},
			cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("the environment overrides the file for one alias", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(
			[]string{"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=2"},
			writeConfig(t, fixture(t, "routing/hyphen-alias.yaml")),
		)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 2}, cfg.Routing.Providers["commandcode"].Models)
	})

	t.Run("the file and the environment do not conflict across sources", func(t *testing.T) {
		t.Parallel()
		// The escaped spelling addresses the hyphenated alias and the file
		// keeps its underscore alias: two keys, one source each, no conflict.
		cfg, err := load(
			[]string{"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=5"},
			writeConfig(t, fixture(t, "routing/hyphen-and-underscore-aliases.yaml")),
		)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"free-coding": 5, "free_coding": 2},
			cfg.Routing.Providers["commandcode"].Models)
	})
}

// TestEnvCollisions covers the startup error for variables that address one
// configuration path.
func TestEnvCollisions(t *testing.T) {
	t.Parallel()

	const (
		literal = "QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE-CODING=1"
		escaped = "QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING=2"
		under   = "QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING=3"
	)

	t.Run("two variables", func(t *testing.T) {
		t.Parallel()
		_, err := loadEnvOnly(t, envAliasFreeCoding, envProviderRank, literal, escaped)
		require.EqualError(t, err, "environment: conflicting variables: "+
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE-CODING, "+
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING "+
			"all set routing.providers.commandcode.models.free-coding")
	})

	t.Run("three variables", func(t *testing.T) {
		t.Parallel()
		_, err := loadEnvOnly(t, envAliasFreeCoding, envProviderRank, literal, escaped, under)
		require.EqualError(t, err, "environment: conflicting variables: "+
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE-CODING, "+
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING, "+
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING "+
			"all set routing.providers.commandcode.models.free-coding")
	})

	t.Run("the error does not depend on the environment order", func(t *testing.T) {
		t.Parallel()
		const want = "environment: conflicting variables: " +
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE-CODING, " +
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_CODING, " +
			"QUOTA_ROUTER_ROUTING__PROVIDERS__COMMANDCODE__MODELS__FREE_H_CODING " +
			"all set routing.providers.commandcode.models.free-coding"
		for _, order := range [][]string{
			{envAliasFreeCoding, envProviderRank, literal, escaped, under},
			{under, escaped, literal, envProviderRank, envAliasFreeCoding},
		} {
			_, err := loadEnvOnly(t, order...)
			require.EqualError(t, err, want)
		}
	})

	t.Run("nothing is loaded", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_SERVER__ADDR=:9090", literal, escaped)
		require.Error(t, err)
		assert.Equal(t, Config{}, cfg)
	})
}

// TestEnvDuplicates covers the environment that carries one name twice: the
// loader must not pick a winner by order.
func TestEnvDuplicates(t *testing.T) {
	t.Parallel()

	t.Run("the same name twice is an error", func(t *testing.T) {
		t.Parallel()
		_, err := loadEnvOnly(t,
			"QUOTA_ROUTER_SERVER__ADDR=:9090",
			"QUOTA_ROUTER_SERVER__ADDR=:7070",
		)
		require.EqualError(t, err, "environment: duplicate variable: QUOTA_ROUTER_SERVER__ADDR")
	})

	t.Run("the error names every duplicate, in order", func(t *testing.T) {
		t.Parallel()
		_, err := loadEnvOnly(t,
			"QUOTA_ROUTER_SERVER__ADDR=:9090",
			"QUOTA_ROUTER_AUTH__TOKEN=first",
			"QUOTA_ROUTER_SERVER__ADDR=:7070",
			"QUOTA_ROUTER_AUTH__TOKEN=second",
		)
		require.EqualError(t, err, "environment: duplicate variable: "+
			"QUOTA_ROUTER_AUTH__TOKEN, QUOTA_ROUTER_SERVER__ADDR")
	})

	t.Run("the error does not depend on the environment order", func(t *testing.T) {
		t.Parallel()
		const want = "environment: duplicate variable: QUOTA_ROUTER_SERVER__ADDR"
		for _, order := range [][]string{
			{"QUOTA_ROUTER_SERVER__ADDR=:9090", "QUOTA_ROUTER_SERVER__ADDR=:7070"},
			{"QUOTA_ROUTER_SERVER__ADDR=:7070", "QUOTA_ROUTER_SERVER__ADDR=:9090"},
		} {
			_, err := loadEnvOnly(t, order...)
			require.EqualError(t, err, want)
		}
	})

	t.Run("an empty value is unset, not a duplicate", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_SERVER__ADDR=:9090",
			"QUOTA_ROUTER_SERVER__ADDR=",
		)
		require.NoError(t, err)
		assert.Equal(t, ":9090", cfg.Server.Addr)
	})

	t.Run("nothing is loaded", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t,
			"QUOTA_ROUTER_SERVER__ADDR=:9090",
			"QUOTA_ROUTER_SERVER__ADDR=:7070",
		)
		require.Error(t, err)
		assert.Equal(t, Config{}, cfg)
	})
}

// TestEnvCompatibility covers the rules that must keep working: the
// deprecated flat names, the nested names and the empty value.
func TestEnvCompatibility(t *testing.T) {
	t.Parallel()

	t.Run("the deprecated flat name still works", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_ADDR=:9090")
		require.NoError(t, err)
		assert.Equal(t, ":9090", cfg.Server.Addr)
	})

	t.Run("the nested name wins over the deprecated flat name", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_ADDR=:9090", "QUOTA_ROUTER_SERVER__ADDR=:7070")
		require.NoError(t, err)
		assert.Equal(t, ":7070", cfg.Server.Addr)
	})

	t.Run("a mixed-case nested name wins over the deprecated flat name", func(t *testing.T) {
		t.Parallel()
		// Names are case folded, so the mixed-case spelling of the current
		// name is the current name and gives way to the deprecated flat one.
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_ADDR=:9090", "QUOTA_ROUTER_Server__Addr=:7070")
		require.NoError(t, err)
		assert.Equal(t, ":7070", cfg.Server.Addr)
	})

	t.Run("a mixed-case deprecated flat name gives way to the current name", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_Addr=:9090", "QUOTA_ROUTER_SERVER__ADDR=:7070")
		require.NoError(t, err)
		assert.Equal(t, ":7070", cfg.Server.Addr)
	})

	t.Run("an empty value is unset", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t, "QUOTA_ROUTER_SERVER__ADDR=")
		require.NoError(t, err)
		assert.Equal(t, Default().Server.Addr, cfg.Server.Addr)
	})

	t.Run("the defaults need no environment", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadEnvOnly(t)
		require.NoError(t, err)
		assert.Equal(t, Default().Server.Addr, cfg.Server.Addr)
	})
}
