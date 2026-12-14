package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The id of a provider is a segment of the name of the variable that holds
// its credential, so it must be addressable from the environment: lowercase
// letters, digits and a hyphen, and never the reserved escape.
func TestTheProviderIDMustBeAddressableFromTheEnvironment(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"commandcode", "foo-bar", "provider123"} {
		assert.True(t, ValidProviderID(id), "the provider id %q must be accepted", id)
	}
	for _, id := range []string{"", "a_h_b", "FooBar", "foo/bar", "foo bar", "foo_bar", "foo.bar"} {
		assert.False(t, ValidProviderID(id), "the provider id %q must be refused", id)
	}
}

// A configuration that names a provider the environment cannot address is
// refused before the services start, and the error names the id and the
// format it must have.
func TestTheConfigurationRefusesAProviderIDTheEnvironmentCannotAddress(t *testing.T) {
	for _, id := range []string{"a_h_b", "FooBar", "foo/bar", "foo bar"} {
		path := writeConfig(t, "providers:\n  "+id+":\n    base_url: https://api.example.test/v1\n")
		cleanEnv(t)
		_, err := load(nil, path)
		require.Error(t, err, "the provider id %q must be refused", id)
		assert.Contains(t, err.Error(), id)
		assert.Contains(t, err.Error(), "lowercase letters, digits and hyphens")
	}
}

// A provider whose id the environment can address is accepted: the rule
// refuses the ids that could never be set, and nothing else.
func TestTheConfigurationAcceptsAProviderIDTheEnvironmentCanAddress(t *testing.T) {
	for _, id := range []string{"commandcode", "foo-bar", "provider123"} {
		path := writeConfig(t, "providers:\n  "+id+":\n    base_url: https://api.example.test/v1\n")
		cleanEnv(t)
		cfg, err := load(nil, path)
		require.NoError(t, err, "the provider id %q must be accepted", id)
		assert.Contains(t, cfg.Providers, id)
	}
}

// The name of the variable that holds the credential of a provider and the
// name the loader reads are one name: an accepted id addresses its own
// provider and no other one.
func TestTheAcceptedProviderIDIsReadByTheLoader(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"commandcode", "foo-bar", "provider123"} {
		name := EnvProviderAPIKeyName(id)
		cfg, err := loadEnvOnly(t, name+"=the-secret")
		require.NoError(t, err)
		provider, known := cfg.Providers[id]
		require.True(t, known, "the loader did not read the provider %q", id)
		assert.Equal(t, "the-secret", string(provider.APIKey))
		for other := range cfg.Providers {
			assert.Equal(t, id, other, "the loader read another provider than %q", id)
		}
	}
}

// A provider id that carries the reserved escape addresses another provider
// in the environment, so it is refused instead of being silently wrong.
func TestTheReservedEscapeIsRefusedInAProviderID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "QUOTA_ROUTER_PROVIDERS__A_H_B__API_KEY", EnvProviderAPIKeyName("a_h_b"))
	assert.False(t, ValidProviderID("a_h_b"))
}
