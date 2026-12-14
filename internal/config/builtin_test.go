package config

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// builtInProviders are the providers the repository ships a definition for.
// The definitions are public metadata: endpoints, protocol and capabilities.
// A credential never appears in them.
var builtInProviders = map[string]struct {
	// inferenceBaseURL is where the requests of the clients go.
	inferenceBaseURL string
	// listingPath is the documented path of the model listing.
	listingPath string
}{
	"commandcode": {inferenceBaseURL: "https://api.commandcode.ai/provider", listingPath: "/v1/models"},
	"minimax":     {inferenceBaseURL: "https://api.minimax.io/v1", listingPath: "/models"},
}

// canonicalSource is the canonical configuration of the deployment. It is the
// file the Bifrost configuration is generated from.
func canonicalSource(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "deploy", "bifrost-config.source.yaml")
}

// The canonical source carries the definitions of the built-in providers, so
// a fresh checkout can serve them without the operator reverse-engineering
// the endpoints.
func TestTheCanonicalSourceDefinesTheBuiltInProviders(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, canonicalSource(t))

	cfg, err := Load()
	require.NoError(t, err)

	for name, want := range builtInProviders {
		provider, known := cfg.Providers[name]
		require.True(t, known, "the canonical source has no provider %q", name)
		assert.Equal(t, want.inferenceBaseURL, provider.InferenceBaseURL, "provider %q names another inference endpoint", name)
		assert.True(t, provider.Discovery.Enabled, "provider %q declares no model listing", name)
		assert.Equal(t, want.listingPath, provider.Discovery.Path, "provider %q names another listing path", name)
		assert.Equal(t, "bearer", provider.Discovery.Auth, "provider %q names another authentication shape", name)
		assert.Equal(t, "openai", provider.Gateway.BaseProviderType, "provider %q speaks another protocol", name)
		assert.True(t, provider.Gateway.AllowedRequests["chat_completion"], "provider %q may not serve a chat completion", name)
		assert.True(t, provider.Gateway.AllowedRequests["list_models"], "provider %q may not serve a model listing", name)
		assert.Equal(t, "", string(provider.APIKey), "the definition of a built-in provider carries no credential")
	}
}

// The example configuration carries the same definitions, so an operator who
// starts from the example gets the built-in providers without writing them.
func TestTheExampleConfigurationDefinesTheBuiltInProviders(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, filepath.Join("..", "..", "config.example.yaml"))

	cfg, err := Load()
	require.NoError(t, err)

	for name, want := range builtInProviders {
		provider, known := cfg.Providers[name]
		require.True(t, known, "the example configuration has no provider %q", name)
		assert.Equal(t, want.inferenceBaseURL, provider.InferenceBaseURL)
		assert.Equal(t, want.listingPath, provider.Discovery.Path)
	}

	// The discovery has a cadence of its own, so it never runs in the path of
	// a request.
	assert.Equal(t, 6*time.Hour, cfg.ModelDiscovery.Interval)
	assert.Greater(t, cfg.ModelDiscovery.RequestTimeout, time.Duration(0))
}

// A provider definition that contradicts itself is refused at startup: a
// definition that names a gateway shape without an inference endpoint, or a
// listing without the endpoint it is appended to, would produce a deployment
// that looks configured and cannot work.
func TestAContradictoryProviderDefinitionIsRefused(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "a gateway shape without an inference endpoint",
			body: `
providers:
  broken:
    gateway:
      base_provider_type: openai
      allowed_requests:
        chat_completion: true
`,
			want: "providers.broken.inference_base_url is required",
		},
		{
			name: "a listing without an inference endpoint",
			body: `
providers:
  broken:
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
`,
			want: "providers.broken.inference_base_url is required",
		},
		{
			name: "a listing without a path",
			body: `
providers:
  broken:
    inference_base_url: https://api.example.test/v1
    discovery:
      enabled: true
      auth: bearer
`,
			want: "providers.broken.discovery.path is required",
		},
		{
			name: "a listing without an authentication shape",
			body: `
providers:
  broken:
    inference_base_url: https://api.example.test/v1
    discovery:
      enabled: true
      path: /v1/models
`,
			want: "providers.broken.discovery.auth is required",
		},
		{
			name: "a listing that is not switched on",
			body: `
providers:
  broken:
    inference_base_url: https://api.example.test/v1
    discovery:
      path: /v1/models
      auth: bearer
`,
			want: "providers.broken.discovery describes a listing but discovery is disabled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(ConfigFileEnv, writeConfig(t, tc.body))

			_, err := Load()
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// A provider may not name a discovery path that is not absolute: the path is
// appended to the inference endpoint, so it has to start at the root.
func TestARelativeDiscoveryPathIsRefused(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
providers:
  broken:
    inference_base_url: https://api.example.test/v1
    discovery:
      enabled: true
      path: v1/models
      auth: bearer
`))

	_, err := Load()
	require.Error(t, err)
	assert.ErrorContains(t, err, "discovery.path")
}

// A provider without a listing keeps its explicit local model entries: the
// discovery is off unless a provider asks for it.
func TestAProviderWithoutAListingIsAccepted(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
providers:
  quiet:
    base_url: https://api.example.test/v1
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.False(t, cfg.Providers["quiet"].Discovery.Enabled)
}
