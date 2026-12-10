package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type runtimeCompatMatrix struct {
	Issue  string `json:"issue"`
	Status string `json:"status"`
	Pinned struct {
		CodexRouterRevision string `json:"codex_router_revision"`
		CodexRouterVersion  string `json:"codex_router_version"`
		CodexClientVersion  string `json:"codex_client_version"`
		LiteLLMImage        string `json:"litellm_image"`
	} `json:"pinned"`
	Architecture struct {
		AcceptedPath                 string   `json:"accepted_path"`
		RouteOwner                   string   `json:"route_owner"`
		ProtocolAdapter              string   `json:"protocol_adapter"`
		InferenceGateway             string   `json:"inference_gateway"`
		RequestScopedIdentity        []string `json:"request_scoped_identity"`
		GlobalLatestDecisionFallback bool     `json:"global_latest_decision_fallback"`
		DirectProviderBypassAllowed  bool     `json:"direct_provider_bypass_allowed"`
	} `json:"architecture"`
	Models []struct {
		Alias      string `json:"alias"`
		Provider   string `json:"provider"`
		Model      string `json:"model"`
		Deployment string `json:"deployment"`
		BaseURL    string `json:"base_url"`
	} `json:"models"`
	Features []struct {
		Feature    string `json:"feature"`
		Fast       string `json:"fast"`
		FreeCoding string `json:"free-coding"`
		Evidence   string `json:"evidence"`
	} `json:"features"`
	Blockers []struct {
		Issue  int    `json:"issue"`
		Reason string `json:"reason"`
	} `json:"blockers"`
}

func TestRuntimeCompatibilityContractFixture(t *testing.T) {
	root := repositoryRoot(t)
	matrix := readRuntimeCompatMatrix(t, filepath.Join(root, "docs", "fixtures", "codex-router", "runtime-compatibility-matrix.json"))
	spike := readJSONMap(t, filepath.Join(root, "docs", "fixtures", "codex-router", "codex-router-spike-report.json"))
	custom := readJSONMap(t, filepath.Join(root, "docs", "fixtures", "codex-router", "custom-endpoint-spike-report.json"))

	assert.Equal(t, "gazon1/quota-router#167", matrix.Issue)
	assert.Equal(t, "CONTRACT_LOCKED_RUNTIME_NO_GO", matrix.Status)

	// Pinned versions must match the existing spike evidence.
	assert.Equal(t, jsonString(t, spike, "pinned", "codex_router", "revision"), matrix.Pinned.CodexRouterRevision)
	assert.Equal(t, jsonString(t, spike, "pinned", "codex_router", "version"), matrix.Pinned.CodexRouterVersion)
	assert.Equal(t, jsonString(t, spike, "pinned", "codex_client"), matrix.Pinned.CodexClientVersion)
	assert.Equal(t, jsonString(t, spike, "pinned", "litellm_image"), matrix.Pinned.LiteLLMImage)
	assert.Equal(t, matrix.Pinned.CodexRouterRevision, jsonString(t, custom, "pinned", "codex_router", "revision"))
	assert.Equal(t, matrix.Pinned.CodexClientVersion, jsonString(t, custom, "pinned", "codex_client"))
	assert.Equal(t, matrix.Pinned.LiteLLMImage, jsonString(t, custom, "pinned", "litellm_image"))

	// Architecture invariants.
	assert.Equal(t, "go-controller", matrix.Architecture.RouteOwner)
	assert.Equal(t, "codex-router", matrix.Architecture.ProtocolAdapter)
	assert.Equal(t, "central-litellm", matrix.Architecture.InferenceGateway)
	assert.Equal(t, []string{"decision_id", "session_id"}, matrix.Architecture.RequestScopedIdentity)
	assert.False(t, matrix.Architecture.GlobalLatestDecisionFallback)
	assert.False(t, matrix.Architecture.DirectProviderBypassAllowed)

	// The contract only covers the selected managed aliases and their real deployment identities.
	catalogue := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	liteLLMModels := readLiteLLMDeployments(t, filepath.Join(root, "deploy", "litellm-config.yaml"))
	require.Len(t, matrix.Models, 2)
	byAlias := map[string]struct {
		Provider   string
		Model      string
		Deployment string
	}{}
	for _, m := range matrix.Models {
		byAlias[m.Alias] = struct {
			Provider   string
			Model      string
			Deployment string
		}{Provider: m.Provider, Model: m.Model, Deployment: m.Deployment}
		entry, ok := catalogue.LiteLLM.ModelAliases[m.Alias]
		require.True(t, ok, "catalogue missing alias %s", m.Alias)
		assert.Equal(t, entry.Model, m.Model)
		assert.Equal(t, entry.Deployment, m.Deployment)
		assert.Equal(t, entry.Deployment, liteLLMModels[m.Alias])
		assert.Equal(t, entry.Deployment, liteLLMModels[entry.Model])
	}
	assert.Contains(t, byAlias, "fast")
	assert.Contains(t, byAlias, "free-coding")

	// The blocking gaps must stay explicit.
	blockerIssues := map[int]bool{}
	for _, b := range matrix.Blockers {
		blockerIssues[b.Issue] = true
		assert.NotEmpty(t, b.Reason)
	}
	assert.True(t, blockerIssues[165])
	assert.True(t, blockerIssues[166])

	features := map[string]struct{ Fast, Free string }{}
	for _, f := range matrix.Features {
		features[f.Feature] = struct{ Fast, Free string }{Fast: f.Fast, Free: f.FreeCoding}
		assert.NotEmpty(t, f.Evidence)
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.Evidence)))
		if err != nil {
			// Evidence may be an issue reference, not a file.
			assert.Contains(t, f.Evidence, "#")
		}
	}
	// Known hard gaps from #156 spike remain explicit.
	assert.Equal(t, "blocked", features["request_scoped_metadata_propagation_via_codex_router"].Fast)
	assert.Equal(t, "blocked", features["request_scoped_metadata_propagation_via_codex_router"].Free)
	assert.Equal(t, "unsupported", features["cancellation_propagation"].Fast)
	assert.Equal(t, "lossy", features["reasoning_fields"].Fast)
}

func readRuntimeCompatMatrix(t *testing.T, path string) runtimeCompatMatrix {
	t.Helper()
	var m runtimeCompatMatrix
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &m))
	return m
}

func readJSONMap(t *testing.T, path string) map[string]any {
	t.Helper()
	var m map[string]any
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &m))
	return m
}

func jsonString(t *testing.T, m map[string]any, path ...string) string {
	t.Helper()
	var cur any = m
	for _, key := range path {
		obj, ok := cur.(map[string]any)
		require.True(t, ok, "path %v", path)
		cur, ok = obj[key]
		require.True(t, ok, "missing key %s in %v", key, path)
	}
	s, ok := cur.(string)
	require.True(t, ok, "expected string at %v", path)
	return s
}
