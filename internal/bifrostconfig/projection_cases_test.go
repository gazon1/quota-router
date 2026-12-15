package bifrostconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/gazon1/quota-router/internal/config"
)

// catalogueWith builds a catalogue with the providers and the aliases of a
// test. The deployment identity of an alias names the provider instance the
// gateway dispatches to.
func catalogueWith(providers map[string]config.Provider, aliases map[string]config.Model) config.Config {
	cfg := config.Default()
	cfg.Providers = providers
	cfg.LiteLLM.ModelAliases = aliases
	return cfg
}

// providerOf builds a provider that can serve chat completions.
func providerOf(baseURL string) config.Provider {
	return config.Provider{
		InferenceBaseURL: baseURL,
		Gateway: config.Gateway{
			AllowedRequests: map[string]bool{"chat_completion": true},
		},
	}
}

// A provider that is disabled is not exposed: the gateway never dispatches
// to it, so its instances are not projected.
func TestGenerateSkipsADisabledProvider(t *testing.T) {
	on := true
	disabled := false
	minimax := providerOf("https://api.example.test/minimax")
	minimax.Enabled = &disabled
	cfg := catalogueWith(
		map[string]config.Provider{
			"commandcode": providerOf("https://api.example.test/provider"),
			"minimax":     minimax,
		},
		map[string]config.Model{
			"free-coding": {
				Model:      "commandcode/stealth/glyph-cluster:free",
				Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
				Enabled:    &on,
			},
			"other": {
				Model:      "minimax/other:free",
				Deployment: "minimax-account-a/other:free",
				Enabled:    &on,
			},
		},
	)
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	providers, _ := document["providers"].(map[string]any)
	if _, projected := providers["minimax-account-a"]; projected {
		t.Fatalf("providers = %v, want the disabled provider to be absent", providers)
	}
	if _, projected := providers["commandcode-account-a"]; !projected {
		t.Fatalf("providers = %v, want the enabled provider to be projected", providers)
	}
}

// One account may serve several models: the instance is one key with the
// models of the account, not a key per model.
func TestGenerateProjectsSeveralModelsOfOneAccount(t *testing.T) {
	on := true
	cfg := catalogueWith(
		map[string]config.Provider{"commandcode": providerOf("https://api.example.test/provider")},
		map[string]config.Model{
			"free-coding": {
				Model:      "commandcode/stealth/glyph-cluster:free",
				Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
				Enabled:    &on,
			},
			"fast": {
				Model:      "commandcode/stealth/glyph-cluster:fast",
				Deployment: "commandcode-account-a/stealth/glyph-cluster:fast",
				Enabled:    &on,
			},
		},
	)
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	providers, _ := document["providers"].(map[string]any)
	if len(providers) != 1 {
		t.Fatalf("providers = %v, want one instance for the account", providers)
	}
	instance, _ := providers["commandcode-account-a"].(map[string]any)
	keys, _ := instance["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("keys = %v, want exactly one key per instance", keys)
	}
	key, _ := keys[0].(map[string]any)
	names, _ := key["models"].([]string)
	if len(names) == 0 {
		if any, ok := key["models"].([]any); ok {
			for _, model := range any {
				names = append(names, model.(string))
			}
		}
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "stealth/glyph-cluster:fast" || names[1] != "stealth/glyph-cluster:free" {
		t.Fatalf("models = %v, want the two models of the account", names)
	}
}

// Two accounts of one provider are two instances with two keys: the
// accounts are not merged into one pool of keys.
func TestGenerateProjectsSeveralAccountsOfOneProvider(t *testing.T) {
	on := true
	cfg := catalogueWith(
		map[string]config.Provider{"commandcode": providerOf("https://api.example.test/provider")},
		map[string]config.Model{
			"free-coding": {
				Model:      "commandcode/stealth/glyph-cluster:free",
				Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
				Enabled:    &on,
			},
			"free-coding-b": {
				Model:      "commandcode/stealth/glyph-cluster:free",
				Deployment: "commandcode-account-b/stealth/glyph-cluster:free",
				Enabled:    &on,
			},
		},
	)
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	providers, _ := document["providers"].(map[string]any)
	if len(providers) != 2 {
		t.Fatalf("providers = %v, want one instance per account", providers)
	}
	want := map[string]string{
		"commandcode-account-a": "env.COMMANDCODE_API_KEY_A",
		"commandcode-account-b": "env.COMMANDCODE_API_KEY_B",
	}
	for name, wantValue := range want {
		instance, _ := providers[name].(map[string]any)
		keys, _ := instance["keys"].([]any)
		if len(keys) != 1 {
			t.Fatalf("the keys of %s = %v, want exactly one key per instance", name, keys)
		}
		key, _ := keys[0].(map[string]any)
		if key["value"] != wantValue {
			t.Fatalf("the key value of %s = %v, want %v", name, key["value"], wantValue)
		}
	}
}

// A deployment identity that names another provider, another model or no
// account is refused: the gateway would dispatch to an instance the
// catalogue does not describe.
func TestGenerateRefusesAWrongDeploymentIdentity(t *testing.T) {
	on := true
	cases := []struct {
		name       string
		deployment string
		model      string
	}{
		{"no model", "commandcode-account-a", "commandcode/stealth/glyph-cluster:free"},
		{"no account", "commandcode/stealth/glyph-cluster:free", "commandcode/stealth/glyph-cluster:free"},
		{"another provider", "minimax-account-a/stealth/glyph-cluster:free", "commandcode/stealth/glyph-cluster:free"},
		{"another model", "commandcode-account-a/other:free", "commandcode/stealth/glyph-cluster:free"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := catalogueWith(
				map[string]config.Provider{"commandcode": providerOf("https://api.example.test/provider")},
				map[string]config.Model{
					"free-coding": {
						Model:      tc.model,
						Deployment: tc.deployment,
						Enabled:    &on,
					},
				},
			)
			if _, err := Generate(cfg, DefaultOptions()); err == nil {
				t.Fatalf("the identity %q was accepted, want a refusal", tc.deployment)
			}
		})
	}
}

// The committed configuration has the shape Bifrost expects: the fields the
// gateway reads are there, the authentication is on and a managed request is
// dispatched once. A document Bifrost would refuse never reaches a
// deployment.
func TestTheCommittedConfigurationHasTheShapeBifrostExpects(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "bifrost-config.json"))
	if err != nil {
		t.Fatalf("read the committed configuration: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse the committed configuration: %v", err)
	}
	client, _ := document["client"].(map[string]any)
	if client["enforce_auth_on_inference"] != true {
		t.Fatalf("client = %v, want the inference endpoint to be authenticated", client)
	}
	governance, _ := document["governance"].(map[string]any)
	keys, _ := governance["virtual_keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("virtual keys = %v, want the key of the Codex Router", keys)
	}
	key, _ := keys[0].(map[string]any)
	if key["value"] != "env.BIFROST_VIRTUAL_KEY" || key["is_active"] != true {
		t.Fatalf("virtual key = %v, want the active key of the environment", key)
	}
	plugins, _ := document["plugins"].([]any)
	if len(plugins) != 1 {
		t.Fatalf("plugins = %v, want the plugin of the hook", plugins)
	}
	plugin, _ := plugins[0].(map[string]any)
	if plugin["name"] != "quota-decision" || plugin["enabled"] != true {
		t.Fatalf("plugin = %v, want the enabled plugin of the hook", plugin)
	}
	pluginConfig, _ := plugin["config"].(map[string]any)
	for _, field := range []string{
		"controller_url", "controller_token", "provider_instances", "decision_header", "session_header",
		"usage_url", "usage_token", "usage_outbox_path", "usage_outbox_max_events", "usage_outbox_max_bytes",
	} {
		if _, present := pluginConfig[field]; !present {
			t.Fatalf("the plugin configuration has no %q: %v", field, pluginConfig)
		}
	}
	if pluginConfig["usage_outbox_path"] != "/app/data/usage-outbox" {
		t.Fatalf("usage_outbox_path = %v, want the spool on the volume of the deployment", pluginConfig["usage_outbox_path"])
	}
	providers, _ := document["providers"].(map[string]any)
	if len(providers) == 0 {
		t.Fatalf("providers = %v, want the instances of the catalogue", providers)
	}
	for name, rawInstance := range providers {
		instance, _ := rawInstance.(map[string]any)
		instanceKeys, _ := instance["keys"].([]any)
		if len(instanceKeys) != 1 {
			t.Fatalf("the keys of %s = %v, want exactly one key per instance", name, instanceKeys)
		}
		network, _ := instance["network_config"].(map[string]any)
		if network["max_retries"] != float64(0) {
			t.Fatalf("the max_retries of %s = %v, want a managed request to be dispatched once", name, network["max_retries"])
		}
		custom, _ := instance["custom_provider_config"].(map[string]any)
		allowed, _ := custom["allowed_requests"].(map[string]any)
		if len(allowed) == 0 {
			t.Fatalf("the allowed requests of %s = %v, want the requests of the provider", name, allowed)
		}
		for request, permitted := range allowed {
			if _, boolean := permitted.(bool); !boolean {
				t.Fatalf("the allowed request %q of %s = %v, want a boolean", request, name, permitted)
			}
		}
	}
}
