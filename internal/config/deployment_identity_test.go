package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type controllerCatalogueDoc struct {
	Catalogue struct {
		Aliases map[string]struct {
			Model      string `yaml:"model"`
			Deployment string `yaml:"deployment"`
			Enabled    *bool  `yaml:"enabled"`
		} `yaml:"aliases"`
	} `yaml:"catalogue"`
}

// The deployment identity of an alias names the provider instance the gateway
// dispatches to: "<provider>-account-<account>/<model>". One instance is one
// account and one key, so the account is part of the identity. The prefixes the
// removed proxy baseline used are gone.
func TestProductionDeploymentIdentityNamesTheGatewayInstance(t *testing.T) {
	root := repositoryRoot(t)
	main := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	template := readControllerCatalogue(t, filepath.Join(root, "cmd", "quota-controller", "templates", "config.example.yaml"))

	for _, alias := range []string{"fast", "free-coding"} {
		t.Run(alias, func(t *testing.T) {
			entry, ok := main.Catalogue.Aliases[alias]
			require.True(t, ok, "production catalogue is missing alias %s", alias)
			require.NotEmpty(t, entry.Deployment, "alias %s has no deployment identity", alias)
			assert.Equal(t, entry, template.Catalogue.Aliases[alias], "template and root catalogue disagree")

			instance, model, ok := strings.Cut(entry.Deployment, "/")
			require.True(t, ok, "the deployment identity %q is not <instance>/<model>", entry.Deployment)
			provider, account, ok := strings.Cut(instance, "-account-")
			require.True(t, ok, "the deployment instance %q does not name an account of a provider", instance)
			assert.Equal(t, entry.Model, provider+"/"+model, "the deployment identity does not match the canonical model id")
			assert.NotEmpty(t, account, "the deployment instance %q names no account", instance)
		})
	}
}

func TestDeploymentIdentityIsCopiedToRuntime(t *testing.T) {
	m := Model{Model: "minimax/MiniMax-M2.7", Deployment: "minimax-account-a/MiniMax-M2.7"}
	assert.Equal(t, "minimax-account-a/MiniMax-M2.7", m.runtime().Deployment)
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func readControllerCatalogue(t *testing.T, path string) controllerCatalogueDoc {
	t.Helper()
	var doc controllerCatalogueDoc
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(body, &doc))
	return doc
}

func TestLoadRejectsMalformedDeploymentIdentity(t *testing.T) {
	cleanEnv(t)
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__MODEL", "minimax/MiniMax-M2.7")
	t.Setenv("QUOTA_ROUTER_CATALOGUE__ALIASES__FAST__DEPLOYMENT", "not-a-deployment")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalogue.aliases.fast.deployment")
}

func TestLoadRejectsEnabledAliasWithoutDeployment(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
catalogue:
  aliases:
    fast:
      model: minimax/MiniMax-M2.7
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalogue.aliases.fast.deployment must be set")
}

func TestLoadAllowsDisabledAliasWithoutDeployment(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
catalogue:
  aliases:
    retired:
      model: minimax/MiniMax-M2.7
      enabled: false
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Catalogue.Aliases["retired"].Deployment)
}

// The shipped catalogue and the installed template are the same catalogue: an
// operator that initializes a configuration must get the one the project ships.
func TestProductionCatalogueMatchesTheTemplate(t *testing.T) {
	root := repositoryRoot(t)
	main := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	template := readControllerCatalogue(t, filepath.Join(root, "cmd", "quota-controller", "templates", "config.example.yaml"))

	assert.Equal(t, main.Catalogue.Aliases, template.Catalogue.Aliases,
		"the shipped catalogue and the installed template disagree")
}
