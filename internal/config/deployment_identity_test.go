package config

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type controllerCatalogueDoc struct {
	LiteLLM struct {
		ModelAliases map[string]struct {
			Model      string `yaml:"model"`
			Deployment string `yaml:"deployment"`
			Enabled    *bool  `yaml:"enabled"`
		} `yaml:"model_aliases"`
	} `yaml:"litellm"`
}

type liteLLMConfigDoc struct {
	ModelList []struct {
		ModelName     string `yaml:"model_name"`
		LiteLLMParams struct {
			Model string `yaml:"model"`
		} `yaml:"litellm_params"`
	} `yaml:"model_list"`
}

// The controller and LiteLLM use two namespaces: the controller catalogue names
// the public model id (and routing alias), while RoutingContext.candidate_models
// contains the deployment's litellm_params.model. The production files must
// bridge them explicitly.
func TestProductionDeploymentIdentityMatchesLiteLLM(t *testing.T) {
	root := repositoryRoot(t)
	main := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	template := readControllerCatalogue(t, filepath.Join(root, "cmd", "quota-controller", "templates", "config.example.yaml"))
	liteLLMModels := readLiteLLMDeployments(t, filepath.Join(root, "deploy", "litellm-config.yaml"))

	for _, alias := range []string{"fast", "free-coding"} {
		t.Run(alias, func(t *testing.T) {
			entry, ok := main.LiteLLM.ModelAliases[alias]
			require.True(t, ok, "production catalogue is missing alias %s", alias)
			require.NotEmpty(t, entry.Deployment, "alias %s has no deployment identity", alias)
			assert.Equal(t, entry, template.LiteLLM.ModelAliases[alias], "template and root catalogue disagree")

			aliasDeployment, ok := liteLLMModels[alias]
			require.True(t, ok, "LiteLLM config has no model_name %q", alias)
			assert.Equal(t, entry.Deployment, aliasDeployment, "alias %s deployment identity does not match litellm_params.model", alias)

			modelDeployment, ok := liteLLMModels[entry.Model]
			require.True(t, ok, "controller model %q is not served by LiteLLM", entry.Model)
			assert.Equal(t, entry.Deployment, modelDeployment, "controller model %q and alias %q point at different deployments", entry.Model, alias)
		})
	}
}

func TestDeploymentIdentityIsCopiedToRuntime(t *testing.T) {
	m := Model{Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7"}
	assert.Equal(t, "openai/MiniMax-M2.7", m.runtime().Deployment)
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

func readLiteLLMDeployments(t *testing.T, path string) map[string]string {
	t.Helper()
	var doc liteLLMConfigDoc
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(body, &doc))
	out := make(map[string]string, len(doc.ModelList))
	for _, entry := range doc.ModelList {
		out[entry.ModelName] = entry.LiteLLMParams.Model
	}
	return out
}

func TestLoadRejectsMalformedDeploymentIdentity(t *testing.T) {
	cleanEnv(t)
	t.Setenv("QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FAST__MODEL", "minimax/MiniMax-M2.7")
	t.Setenv("QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FAST__DEPLOYMENT", "not-a-deployment")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "litellm.model_aliases.fast.deployment")
}

func TestLoadRejectsEnabledAliasWithoutDeployment(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
`))

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "litellm.model_aliases.fast.deployment must be set")
}

func TestLoadAllowsDisabledAliasWithoutDeployment(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  model_aliases:
    retired:
      model: minimax/MiniMax-M2.7
      enabled: false
`))

	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.LiteLLM.ModelAliases["retired"].Deployment)
}

// The whole catalogue is a projection of the Go configuration, and the proxy
// must serve it exactly: every model name is served under the deployment the
// catalogue names, and every enabled alias is served under the same one. The
// parity test is what keeps the projection honest, so it covers every entry
// and not only the two the routing decisions use.
func TestProductionCatalogueMatchesLiteLLM(t *testing.T) {
	root := repositoryRoot(t)
	main := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	template := readControllerCatalogue(t, filepath.Join(root, "cmd", "quota-controller", "templates", "config.example.yaml"))
	liteLLMModels := readLiteLLMDeployments(t, filepath.Join(root, "deploy", "litellm-config.yaml"))

	assert.Equal(t, main.LiteLLM.ModelAliases, template.LiteLLM.ModelAliases,
		"the shipped catalogue and the installed template disagree")

	aliases := make([]string, 0, len(main.LiteLLM.ModelAliases))
	for alias := range main.LiteLLM.ModelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		entry := main.LiteLLM.ModelAliases[alias]
		t.Run(alias, func(t *testing.T) {
			deployment, ok := liteLLMModels[entry.Model]
			require.True(t, ok, "LiteLLM does not serve the model %q", entry.Model)
			assert.Equal(t, entry.Deployment, deployment,
				"the catalogue and LiteLLM name different deployments for %q", entry.Model)

			if entry.Enabled != nil && !*entry.Enabled {
				// A disabled entry is kept in the catalogue and stays
				// configured, but the proxy need not serve its alias.
				return
			}
			aliasDeployment, ok := liteLLMModels[alias]
			require.True(t, ok, "LiteLLM does not serve the enabled alias %q", alias)
			assert.Equal(t, entry.Deployment, aliasDeployment,
				"the alias %q and the model %q point at different deployments", alias, entry.Model)
		})
	}
}
