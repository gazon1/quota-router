package bifrostspike

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestProjectDeployment(t *testing.T) {
	got, err := ProjectDeployment("commandcode/stealth/glyph-cluster:free", "a")
	require.NoError(t, err)
	require.Equal(t, "commandcode-account-a/stealth/glyph-cluster:free", got)
	for _, tc := range []struct{ model, account string }{
		{"", "a"}, {"commandcode", "a"}, {"/model", "a"}, {"commandcode/", "a"}, {"commandcode/model", ""},
	} {
		_, err := ProjectDeployment(tc.model, tc.account)
		require.Error(t, err, "model=%q account=%q", tc.model, tc.account)
	}
}

func TestBifrostConfigIsAProjectionOfCanonicalCatalogue(t *testing.T) {
	root := filepath.Join("..", "..")
	var canonical struct {
		LiteLLM struct {
			ModelAliases map[string]struct {
				Model   string `yaml:"model"`
				Enabled *bool  `yaml:"enabled"`
			} `yaml:"model_aliases"`
		} `yaml:"litellm"`
	}
	data, err := os.ReadFile(filepath.Join(root, "cmd", "quota-controller", "templates", "config.example.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &canonical))

	var bifrost struct {
		Plugins []struct {
			Config struct {
				ProviderInstances []string `json:"provider_instances"`
			} `json:"config"`
		} `json:"plugins"`
		Providers map[string]struct {
			Keys []json.RawMessage `json:"keys"`
		} `json:"providers"`
	}
	data, err = os.ReadFile("config.commandcode.example.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &bifrost))
	require.NotEmpty(t, bifrost.Plugins)
	instances := bifrost.Plugins[0].Config.ProviderInstances
	require.Contains(t, instances, "commandcode-account-a")
	require.Contains(t, instances, "commandcode-account-b")

	enabled := 0
	for alias, entry := range canonical.LiteLLM.ModelAliases {
		if entry.Enabled != nil && !*entry.Enabled {
			continue
		}
		if !strings.HasPrefix(entry.Model, "commandcode/") {
			continue
		}
		enabled++
		projected, err := ProjectDeployment(entry.Model, "a")
		require.NoError(t, err, "alias %s", alias)
		provider, _, ok := strings.Cut(projected, "/")
		require.True(t, ok)
		cfg, ok := bifrost.Providers[provider]
		require.True(t, ok, "Bifrost config is missing projected provider %s for alias %s", provider, alias)
		require.Len(t, cfg.Keys, 1, "provider %s must have exactly one key", provider)
	}
	require.NotZero(t, enabled, "canonical catalogue has no enabled commandcode alias")
}
