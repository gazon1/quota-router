package bifrostconfig

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gazon1/quota-router/internal/config"
)

// The projection turns the catalogue into the gateway configuration: one
// provider instance per account, exactly one key per instance, and the
// models of the instance.
func TestGenerateProjectsTheCatalogue(t *testing.T) {
	on := true
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{
		"commandcode": {
			InferenceBaseURL: "https://api.example.test/provider",
			Gateway: config.Gateway{
				AllowedRequests: map[string]bool{"chat_completion": true},
			},
		},
	}
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"free-coding": {
			Model:      "commandcode/stealth/glyph-cluster:free",
			Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
			Enabled:    &on,
		},
		"retired": {
			Model:      "commandcode/other:free",
			Deployment: "commandcode-account-b/other:free",
			Enabled:    new(bool),
		},
	}
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	providers, _ := document["providers"].(map[string]any)
	if len(providers) != 1 {
		t.Fatalf("providers = %v, want the one enabled instance", providers)
	}
	instance, _ := providers["commandcode-account-a"].(map[string]any)
	keys, _ := instance["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("keys = %v, want exactly one key per instance", keys)
	}
	key, _ := keys[0].(map[string]any)
	if key["value"] != "env.COMMANDCODE_API_KEY_A" {
		t.Fatalf("key value = %v, want the key of the account", key["value"])
	}
	network, _ := instance["network_config"].(map[string]any)
	if network["max_retries"] != 0 {
		t.Fatalf("max_retries = %v, want no retry of a managed request", network["max_retries"])
	}
}

// A catalogue entry that cannot be projected is refused. A configuration
// that is wrong in a way nobody notices is worse than one that is refused.
func TestGenerateRefusesAnEntryItCannotProject(t *testing.T) {
	on := true
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{
		"commandcode": {InferenceBaseURL: "https://api.example.test/provider"},
	}
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"free-coding": {
			Model:      "commandcode/stealth/glyph-cluster:free",
			Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
			Enabled:    &on,
		},
	}
	if _, err := Generate(cfg, DefaultOptions()); err == nil {
		t.Fatal("the projection was accepted, want a refusal of the missing allowed requests")
	}
}

// The virtual key is scoped by the same catalogue that creates the provider
// instances: the instance and the models outside that scope never enter the
// key's provider configs.
func TestGenerateScopesTheVirtualKeyToTheProjectedInstances(t *testing.T) {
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
			"second-account": {
				Model:      "commandcode/other-model:free",
				Deployment: "commandcode-account-b/other-model:free",
				Enabled:    &on,
			},
			"other-gateway": {
				Model:      "minimax/not-projected",
				Deployment: "minimax-account-a/not-projected",
				Enabled:    &on,
			},
		},
	)
	// The gateway serves the providers it names: the entry of another
	// provider belongs to another gateway and is not projected.
	opts := DefaultOptions()
	opts.ProviderIDs = []string{"commandcode"}
	document, err := Generate(cfg, opts)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	governance, _ := document["governance"].(map[string]any)
	keys, _ := governance["virtual_keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("virtual keys = %v, want one key", keys)
	}
	key, _ := keys[0].(map[string]any)
	configs, _ := key["provider_configs"].([]any)
	got := map[string][]string{}
	for _, raw := range configs {
		providerConfig, _ := raw.(map[string]any)
		provider, _ := providerConfig["provider"].(string)
		models, _ := providerConfig["allowed_models"].([]string)
		keyIDs, _ := providerConfig["key_ids"].([]string)
		if len(keyIDs) != 1 || keyIDs[0] != "*" {
			t.Fatalf("key_ids of %s = %v, want every key of the scoped instance", provider, keyIDs)
		}
		got[provider] = models
	}
	if len(got) != 2 ||
		strings.Join(got["commandcode-account-a"], ",") != "stealth/glyph-cluster:fast,stealth/glyph-cluster:free" ||
		strings.Join(got["commandcode-account-b"], ",") != "other-model:free" {
		t.Fatalf("virtual key provider scope = %v, want only the models of each projected instance", got)
	}
	if key["allow_all_providers"] != false {
		t.Fatalf("allow_all_providers = %v, want deny-by-default", key["allow_all_providers"])
	}
}

// Two providers are two instances with two keys and two environments. The
// gateway of the deployment serves Command Code and MiniMax, and neither of
// them may borrow the credential of the other.
func TestGenerateProjectsEveryProviderOfTheCatalogue(t *testing.T) {
	on := true
	cfg := catalogueWith(
		map[string]config.Provider{
			"commandcode": providerOf("https://api.commandcode.ai/provider"),
			"minimax":     providerOf("https://api.minimax.io/v1"),
		},
		map[string]config.Model{
			"free-coding": {
				Model:      "commandcode/stealth/glyph-cluster:free",
				Deployment: "commandcode-account-a/stealth/glyph-cluster:free",
				Enabled:    &on,
			},
			"fast": {
				Model:      "minimax/MiniMax-M2.7",
				Deployment: "minimax-account-a/MiniMax-M2.7",
				Enabled:    &on,
			},
		},
	)
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	providers, _ := document["providers"].(map[string]any)
	for name, wantKey := range map[string]string{
		"commandcode-account-a": "env.COMMANDCODE_API_KEY_A",
		"minimax-account-a":     "env.MINIMAX_API_KEY_A",
	} {
		instance, ok := providers[name].(map[string]any)
		if !ok {
			t.Fatalf("providers = %v, want the instance %s", providers, name)
		}
		keys, _ := instance["keys"].([]any)
		if len(keys) != 1 {
			t.Fatalf("the keys of %s = %v, want exactly one key per instance", name, keys)
		}
		key, _ := keys[0].(map[string]any)
		if key["value"] != wantKey {
			t.Fatalf("the key of %s = %v, want %s", name, key["value"], wantKey)
		}
	}
	// The gateway names the instances it manages one by one, so the decision
	// of the Controller cannot name a provider the deployment does not serve.
	plugins, _ := document["plugins"].([]any)
	plugin, _ := plugins[0].(map[string]any)
	config, _ := plugin["config"].(map[string]any)
	instances, _ := config["provider_instances"].([]string)
	if strings.Join(instances, ",") != "commandcode-account-a,minimax-account-a" {
		t.Fatalf("the managed instances = %v, want the instances of the catalogue", instances)
	}
}

// The committed gateway configuration is the projection of the committed
// catalogue configuration. A hand edit of the generated file fails this
// check, so the file cannot become a second registry.
func TestTheCommittedConfigurationIsTheProjectionOfTheCatalogue(t *testing.T) {
	root := filepath.Join("..", "..")
	source := filepath.Join(root, "deploy", "bifrost-config.source.yaml")
	committed := filepath.Join(root, "deploy", "bifrost-config.json")
	t.Setenv(config.ConfigFileEnv, source)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load the canonical configuration: %v", err)
	}
	document, err := Generate(cfg, DefaultOptions())
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want, err := os.ReadFile(committed)
	if err != nil {
		t.Fatalf("read the committed configuration: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(want), bytes.TrimSpace(payload)) {
		t.Fatal("the committed configuration is not the projection of the catalogue; run cmd/bifrost-config")
	}
}
