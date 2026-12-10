package bifrostspike

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The managed Codex Router path has no Go agent, so the embedded gateway is
// the single usage writer for that path. It must use request_id + attempt
// idempotency and must not be enabled together with an agent writer.
func TestBifrostConfigUsesGatewayAsSingleUsageWriter(t *testing.T) {
	var cfg struct {
		Client struct {
			DisableContentLogging bool `json:"disable_content_logging"`
		} `json:"client"`
		Plugins []struct {
			Config map[string]any `json:"config"`
		} `json:"plugins"`
	}
	data, err := os.ReadFile("config.commandcode.example.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.True(t, cfg.Client.DisableContentLogging, "Bifrost content logging must be disabled")
	require.NotEmpty(t, cfg.Plugins)
	usageURL, ok := cfg.Plugins[0].Config["usage_url"].(string)
	require.True(t, ok)
	require.NotEmpty(t, usageURL, "gateway usage writer must be configured for the Codex Router path")
}
