package bifrostconfig

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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
