package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The capability of a provider is one of three states and nothing else: a
// value that is none of them is a mistake in the configuration and it is
// refused at startup.
func TestLoadRejectsAnInvalidCapabilityValue(t *testing.T) {
	for _, body := range []string{
		`
providers:
  p:
    capabilities:
      model_discovery: maybe
`,
		`
providers:
  p:
    capabilities:
      quota_api: "yes"
`,
		`
providers:
  p:
    capabilities:
      model_discovery: Supported
`,
	} {
		cleanEnv(t)
		t.Setenv(ConfigFileEnv, writeConfig(t, body))

		_, err := Load()
		require.Error(t, err, "an invalid capability is refused")
		assert.ErrorContains(t, err, "capabilities")
	}
}

// The listing of a provider is asked for at an endpoint: a discovery that is
// switched on without the endpoint it is appended to, or without the path of
// the listing, or without the way of the credential, cannot work and it is
// refused at startup.
func TestLoadRefusesADiscoveryWithoutItsEndpoint(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{
			name: "without the endpoint the listing is appended to",
			body: `
providers:
  p:
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
`,
			want: "providers.p.inference_base_url is required when discovery is enabled",
		},
		{
			name: "without the path of the listing",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      enabled: true
      auth: bearer
`,
			want: "providers.p.discovery.path is required when discovery is enabled",
		},
		{
			name: "without the way of the credential",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      enabled: true
      path: /v1/models
`,
			want: "providers.p.discovery.auth is required when discovery is enabled",
		},
		{
			name: "with a listing it does not ask for",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      path: /v1/models
      auth: bearer
`,
			want: "providers.p.discovery describes a listing but discovery is disabled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(ConfigFileEnv, writeConfig(t, tt.body))

			_, err := Load()
			require.Error(t, err, "the contradiction is refused")
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// The capability of a provider and the enablement of the operator are two
// different things, and every combination of them is a configuration that
// works: the capability is metadata, the enablement is the decision of the
// operator, and neither is derived from the other.
//
// The one combination that is refused is the one that contradicts itself: a
// provider that documents no model listing cannot be asked for one.
func TestTheCapabilityOfAProviderAndTheEnablementOfTheOperatorAreApart(t *testing.T) {
	for _, tt := range []struct {
		name        string
		capability  Capability
		discovery   bool
		wantErr     bool
		wantEnabled bool
	}{
		{name: "supported and asked for", capability: CapabilitySupported, discovery: true, wantEnabled: true},
		{name: "supported and not asked for", capability: CapabilitySupported, discovery: false, wantEnabled: false},
		{name: "unknown and asked for", capability: CapabilityUnknown, discovery: true, wantEnabled: true},
		{name: "unknown and not asked for", capability: CapabilityUnknown, discovery: false, wantEnabled: false},
		{name: "unsupported and not asked for", capability: CapabilityUnsupported, discovery: false, wantEnabled: false},
		{name: "unsupported and asked for", capability: CapabilityUnsupported, discovery: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			body := `
providers:
  p:
    inference_base_url: https://api.example.com
    capabilities:
      model_discovery: ` + string(tt.capability) + `
`
			if tt.discovery {
				body += `    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
`
			}
			t.Setenv(ConfigFileEnv, writeConfig(t, body))

			cfg, err := Load()
			if tt.wantErr {
				require.Error(t, err, "the contradiction is refused")
				assert.ErrorContains(t, err, "providers.p.capabilities.model_discovery is unsupported but discovery is enabled")
				return
			}
			require.NoError(t, err)
			// The capability is never the enablement of the operator, and the
			// enablement is never the capability of the provider.
			assert.Equal(t, tt.wantEnabled, cfg.Providers["p"].Discovery.Enabled,
				"the enablement of the operator was changed")
			assert.Equal(t, tt.capability, cfg.Providers["p"].DeclaredModelDiscovery(),
				"the capability of the provider was derived from the configuration")
		})
	}
}
