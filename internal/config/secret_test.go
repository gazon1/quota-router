package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretFile writes a file with the given contents and returns its path.
func secretFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

// TestSecretFileNameNormalization covers the name of a _FILE variable: it is
// normalized like any other environment name, so a hyphen in a segment is
// written as _H_ and the case is folded.
func TestSecretFileNameNormalization(t *testing.T) {
	t.Parallel()

	t.Run("a hyphen in a provider name is written as _H_", func(t *testing.T) {
		t.Parallel()
		file := secretFile(t, "from-file\n")
		cfg, err := load([]string{
			"QUOTA_ROUTER_PROVIDERS__MY_H_PROVIDER__BASE_URL=https://api.example.com/v1",
			"QUOTA_ROUTER_PROVIDERS__MY_H_PROVIDER__API_KEY_FILE=" + file,
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "from-file", string(cfg.Providers["my-provider"].APIKey))
	})

	t.Run("a mixed-case plain variable overrides its file", func(t *testing.T) {
		t.Parallel()
		file := secretFile(t, "from-file\n")
		cfg, err := load([]string{
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__BASE_URL=https://api.minimax.io/v1",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__Api_Key=plain",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE=" + file,
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "plain", string(cfg.Providers["minimax"].APIKey))
	})

	t.Run("an unusable file does not fail a configured value", func(t *testing.T) {
		t.Parallel()
		// The plain variable is set, so the file is never read: an
		// unreadable path must not turn a configured value into an error.
		cfg, err := load([]string{
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__BASE_URL=https://api.minimax.io/v1",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__Api_Key=plain",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE=/nonexistent/secret",
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "plain", string(cfg.Providers["minimax"].APIKey))
	})

	t.Run("a missing file is an error when no plain variable is set", func(t *testing.T) {
		t.Parallel()
		_, err := load([]string{
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__BASE_URL=https://api.minimax.io/v1",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE=/nonexistent/secret",
		}, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE")
	})

	t.Run("a _FILE naming a non-secret setting is still an error", func(t *testing.T) {
		t.Parallel()
		file := secretFile(t, "value\n")
		_, err := load([]string{
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__BASE_URL=https://api.minimax.io/v1",
			"QUOTA_ROUTER_PROVIDERS__MINIMAX__BASE_URL_FILE=" + file,
		}, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "not a secret setting")
	})
}
