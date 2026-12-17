package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The two provider capabilities are independent: a provider that documents a
// model listing does not document a quota API because of it, and the other
// way round.
func TestProviderCapabilitiesAreIndependent(t *testing.T) {
	for _, tt := range []struct {
		name          string
		capabilities  ProviderCapabilities
		wantDiscovery bool
		wantQuotaAPI  bool
	}{
		{
			name:          "a listing does not prove a quota API",
			capabilities:  ProviderCapabilities{ModelDiscovery: CapabilitySupported},
			wantDiscovery: true,
			wantQuotaAPI:  false,
		},
		{
			name:          "a quota API does not prove a listing",
			capabilities:  ProviderCapabilities{QuotaAPI: CapabilitySupported},
			wantDiscovery: false,
			wantQuotaAPI:  true,
		},
		{
			name:          "both can be supported at once",
			capabilities:  ProviderCapabilities{ModelDiscovery: CapabilitySupported, QuotaAPI: CapabilitySupported},
			wantDiscovery: true,
			wantQuotaAPI:  true,
		},
		{
			name:          "unknown is not supported",
			capabilities:  ProviderCapabilities{},
			wantDiscovery: false,
			wantQuotaAPI:  false,
		},
		{
			name:          "unsupported is not supported",
			capabilities:  ProviderCapabilities{ModelDiscovery: CapabilityUnsupported, QuotaAPI: CapabilityUnsupported},
			wantDiscovery: false,
			wantQuotaAPI:  false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Providers = map[string]Provider{"p": {Capabilities: tt.capabilities}}
			cat := cfg.Catalogue()
			got := cat.ProviderCapability("p")
			assert.Equal(t, tt.wantDiscovery, got.SupportsModelDiscovery(), "model discovery")
			assert.Equal(t, tt.wantQuotaAPI, got.SupportsQuotaAPI(), "quota API")
		})
	}
}

// The capabilities of a provider are not inherited by its models: streaming
// and tool calling stay properties of one model.
func TestProviderCapabilitiesAreNotInheritedByItsModels(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]Provider{
		"p": {Capabilities: ProviderCapabilities{ModelDiscovery: CapabilitySupported, QuotaAPI: CapabilitySupported}},
	}
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"plain": {Model: "p/plain"},
	}
	cat := cfg.Catalogue()
	assert.Empty(t, cat.Candidates(Requirements{Streaming: true}),
		"a model of a provider with capabilities must not inherit them")
	assert.Equal(t, []string{"plain"}, cat.Candidates(Requirements{}))
}

// The gateway adapter's transport feature and the upstream model's own
// capability are two things: an adapter that carries a request does not make
// the upstream support it.
func TestGatewayCapabilityDoesNotProveUpstreamSupport(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]Provider{
		"p": {Gateway: Gateway{AllowedRequests: map[string]bool{
			"chat_completion":        true,
			"chat_completion_stream": true,
		}}},
	}
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"plain": {Model: "p/plain"},
	}
	cat := cfg.Catalogue()
	assert.True(t, cat.GatewayCapability("p").Carries("chat_completion_stream"),
		"the adapter carries the request")
	assert.Empty(t, cat.Candidates(Requirements{Streaming: true}),
		"the upstream model is still unverified, so it does not serve a streaming request")
}

// The declared capabilities survive the round trip through the loader.
func TestProviderCapabilitiesSurviveTheLoader(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  base_url: http://127.0.0.1:4000
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
      capabilities:
        streaming: supported
        tool_calling: unknown
providers:
  minimax:
    base_url: https://www.minimax.io/v1
    inference_base_url: https://api.minimax.io
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
    capabilities:
      model_discovery: supported
      quota_api: supported
`))

	cfg, err := Load()
	require.NoError(t, err)
	cap := cfg.Catalogue().ProviderCapability("minimax")
	assert.Equal(t, CapabilitySupported, cap.ModelDiscovery)
	assert.Equal(t, CapabilitySupported, cap.QuotaAPI)
	assert.True(t, cap.SupportsModelDiscovery())
	assert.True(t, cap.SupportsQuotaAPI())
	// The literal "unknown" of a model capability is the unknown state and
	// not a fourth value.
	assert.Equal(t, CapabilityUnknown, cfg.Catalogue().ModelAliases["fast"].Capabilities.ToolCalling)
}

// A configuration that predates the capability block keeps working: the
// capabilities are unknown and nothing else changes.
func TestAConfigurationWithoutCapabilitiesMigrates(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  base_url: http://127.0.0.1:4000
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
providers:
  minimax:
    base_url: https://www.minimax.io/v1
    inference_base_url: https://api.minimax.io
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
`))

	cfg, err := Load()
	require.NoError(t, err, "an existing configuration must keep loading")
	cap := cfg.Catalogue().ProviderCapability("minimax")
	assert.Equal(t, CapabilityUnknown, cap.ModelDiscovery)
	assert.Equal(t, CapabilityUnknown, cap.QuotaAPI)
	assert.False(t, cap.SupportsModelDiscovery())
	assert.False(t, cap.SupportsQuotaAPI())
	// The discovery still runs: the capability is metadata and never the
	// operator's enablement.
	assert.True(t, cfg.Providers["minimax"].Discovery.Enabled)
}

// A declaration that contradicts the operator's configuration is refused at
// startup: a provider that documents no model listing is not asked for one.
func TestLoadRejectsContradictoryProviderCapabilities(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{
			name: "a provider without a listing is asked for one",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
    capabilities:
      model_discovery: unsupported
`,
			want: "providers.p.capabilities.model_discovery is unsupported but discovery is enabled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(ConfigFileEnv, writeConfig(t, tt.body))

			_, err := Load()
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// A capability is descriptive metadata and the enablement of the operator is
// his own decision: the two are never mixed. A provider that documents a
// model listing the operator never asks for, and a provider that documents a
// quota API the operator never reads, are configurations that work: nothing
// about them contradicts anything.
//
// The absence of a capability leaves the state unknown, and the capability is
// never derived from the configuration of the discovery.
func TestLoadAcceptsACapabilityTheOperatorDoesNotUse(t *testing.T) {
	for _, tt := range []struct {
		name            string
		body            string
		discovery       bool
		modelDiscovery  Capability
		quotaAPI        Capability
		wantErrContains string
	}{
		{
			name: "a supported listing that is not asked for",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    capabilities:
      model_discovery: supported
`,
			discovery:      false,
			modelDiscovery: CapabilitySupported,
			quotaAPI:       CapabilityUnknown,
		},
		{
			name: "a supported listing that is asked for",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
    capabilities:
      model_discovery: supported
`,
			discovery:      true,
			modelDiscovery: CapabilitySupported,
			quotaAPI:       CapabilityUnknown,
		},
		{
			name: "a supported quota API without a quota surface",
			body: `
providers:
  p:
    capabilities:
      quota_api: supported
`,
			discovery:      false,
			modelDiscovery: CapabilityUnknown,
			quotaAPI:       CapabilitySupported,
		},
		{
			name: "an unknown capability with a listing that is asked for",
			body: `
providers:
  p:
    inference_base_url: https://api.example.com
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
`,
			discovery:      true,
			modelDiscovery: CapabilityUnknown,
			quotaAPI:       CapabilityUnknown,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(ConfigFileEnv, writeConfig(t, tt.body))

			cfg, err := Load()
			require.NoError(t, err)
			cap := cfg.Catalogue().ProviderCapability("p")
			assert.Equal(t, tt.modelDiscovery, cap.ModelDiscovery)
			assert.Equal(t, tt.quotaAPI, cap.QuotaAPI)
			// The capability is never the enablement of the operator: the
			// discovery runs because the operator switched it on, and it
			// stays off because the operator did not.
			assert.Equal(t, tt.discovery, cfg.Providers["p"].Discovery.Enabled)
		})
	}
}

// A provider-level capability does not belong to a model: the model entry
// carries the capabilities of one model and nothing else.
func TestLoadRejectsAProviderCapabilityOnAModel(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  base_url: http://127.0.0.1:4000
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
      capabilities:
        quota_api: supported
`))

	_, err := Load()
	require.Error(t, err)
	assert.ErrorContains(t, err, "quota_api")
}
