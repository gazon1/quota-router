package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var issueRefRE = regexp.MustCompile(`^#\d+$`)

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
		TargetPath                   string   `json:"target_path"`
		RouteOwner                   string   `json:"route_owner"`
		GatewayOwner                 string   `json:"gateway_owner"`
		AdapterOwner                 string   `json:"adapter_owner"`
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
		ID         string   `json:"id"`
		Class      string   `json:"class"`
		Feature    string   `json:"feature"`
		Fast       string   `json:"fast"`
		FreeCoding string   `json:"free-coding"`
		Upstream   string   `json:"upstream"`
		Evidence   []string `json:"evidence"`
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
	contractDoc, err := os.ReadFile(filepath.Join(root, "docs", "codex-commandcode-runtime-compatibility-contract.md"))
	require.NoError(t, err)

	assert.Equal(t, "gazon1/quota-router#167", matrix.Issue)
	assert.Equal(t, "INVESTIGATION_LOCKED_ADAPTER_AND_GATEWAY_TBD", matrix.Status)
	assert.NotContains(t, matrix.Status, "READY")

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
	assert.Equal(t, "tbd", matrix.Architecture.GatewayOwner)
	assert.Equal(t, "tbd", matrix.Architecture.AdapterOwner)
	assert.Equal(t, []string{"decision_id", "session_id"}, matrix.Architecture.RequestScopedIdentity)
	assert.False(t, matrix.Architecture.GlobalLatestDecisionFallback)
	assert.False(t, matrix.Architecture.DirectProviderBypassAllowed)
	assert.Contains(t, matrix.Architecture.TargetPath, "Go Controller")
	assert.Contains(t, matrix.Architecture.TargetPath, "adapter (TBD)")
	assert.Contains(t, matrix.Architecture.TargetPath, "gateway (TBD)")
	assert.Contains(t, string(contractDoc), "Codex CLI -> Adapter ----------> Go Controller")
	assert.Contains(t, string(contractDoc), "Inference Gateway (TBD) -> Provider")
	assert.Contains(t, string(contractDoc), "inference request + decision_id + session_id")
	assert.NotContains(t, string(contractDoc), "Codex Router (Codex protocol adapter) -> central quota-router LiteLLM")
	assert.NotContains(t, string(contractDoc), "Adapter ----------> Go Controller\n    |\n    v\nSelected inference gateway")

	// The contract only covers the selected managed aliases and their real deployment identities.
	catalogue := readControllerCatalogue(t, filepath.Join(root, "config.example.yaml"))
	liteLLMModels := readLiteLLMDeployments(t, filepath.Join(root, "deploy", "litellm-config.yaml"))
	require.Len(t, matrix.Models, 2)
	seenAliases := map[string]bool{}
	for _, m := range matrix.Models {
		require.NotEmpty(t, m.Alias)
		require.False(t, seenAliases[m.Alias], "duplicate alias %s", m.Alias)
		seenAliases[m.Alias] = true
		entry, ok := catalogue.LiteLLM.ModelAliases[m.Alias]
		require.True(t, ok, "catalogue missing alias %s", m.Alias)
		assert.Equal(t, entry.Model, m.Model)
		assert.Equal(t, entry.Deployment, m.Deployment)
		assert.Equal(t, entry.Deployment, liteLLMModels[m.Alias])
		assert.Equal(t, entry.Deployment, liteLLMModels[entry.Model])
		switch m.Alias {
		case "fast":
			assert.Equal(t, "minimax", m.Provider)
			assert.Equal(t, "https://api.minimax.io/v1", m.BaseURL)
		case "free-coding":
			assert.Equal(t, "commandcode", m.Provider)
			assert.Equal(t, "https://api.commandcode.ai/provider/v1", m.BaseURL)
		default:
			t.Fatalf("unexpected alias %s", m.Alias)
		}
	}
	assert.True(t, seenAliases["fast"])
	assert.True(t, seenAliases["free-coding"])

	allowedStatus := map[string]bool{"supported": true, "partial": true, "lossy": true, "unsupported": true, "unknown": true, "blocked": true}
	allowedClass := map[string]bool{"protocol": true, "provider_model": true, "go_integration": true, "full_managed_path": true}
	allowedUpstream := map[string]bool{"synthetic": true, "real": true, "local_tests": true, "config_test": true, "config_docs": true, "code_tests": true, "none": true}
	requiredIDs := []string{
		"proto_responses_to_chat", "proto_multi_turn_history", "proto_stream_text", "proto_tool_call_translation", "proto_reasoning_fields", "proto_cancellation", "proto_parallel_tool_calls", "proto_json_schema", "proto_multimodal",
		"provider_fast_chat_transport", "provider_freecoding_chat_transport", "provider_deployment_identity", "provider_model_catalogue",
		"go_decision_request_scoped", "go_alias_slice_fail_closed", "go_codex_router_metadata_propagation", "go_no_global_latest_fallback",
		"full_tool_lifecycle_continuation", "full_codex_managed_path", "full_no_direct_bypass", "full_concurrency_isolation", "full_cancel_no_unsafe_replay",
	}
	seenIDs := map[string]bool{}
	seenFeatureNames := map[string]bool{}
	byID := map[string]runtimeCompatMatrixFeature{}
	for _, f := range matrix.Features {
		require.NotEmpty(t, f.ID)
		require.False(t, seenIDs[f.ID], "duplicate feature id %s", f.ID)
		seenIDs[f.ID] = true
		require.NotEmpty(t, f.Feature)
		require.False(t, seenFeatureNames[f.Feature], "duplicate feature %s", f.Feature)
		seenFeatureNames[f.Feature] = true
		require.True(t, allowedClass[f.Class], "bad class %s", f.Class)
		require.True(t, allowedStatus[f.Fast], "bad fast status %s", f.Fast)
		require.True(t, allowedStatus[f.FreeCoding], "bad free-coding status %s", f.FreeCoding)
		require.True(t, allowedUpstream[f.Upstream], "bad upstream %s", f.Upstream)
		require.NotEmpty(t, f.Evidence, "feature %s missing evidence", f.ID)
		for _, e := range f.Evidence {
			if issueRefRE.MatchString(e) {
				continue
			}
			_, err := os.Stat(filepath.Join(root, filepath.FromSlash(e)))
			require.NoError(t, err, "feature %s evidence path missing: %s", f.ID, e)
		}
		assert.Contains(t, string(contractDoc), "`"+f.ID+"`", "contract doc missing feature id %s", f.ID)
		byID[f.ID] = f
	}
	for _, id := range requiredIDs {
		require.Contains(t, byID, id)
	}
	require.Len(t, seenIDs, len(requiredIDs), "feature set must match required IDs exactly")

	// The blocking gaps must stay explicit.
	blockerIssues := map[int]bool{}
	for _, b := range matrix.Blockers {
		blockerIssues[b.Issue] = true
		assert.NotEmpty(t, b.Reason)
	}
	assert.True(t, blockerIssues[168])
	assert.True(t, blockerIssues[166])
	assert.False(t, blockerIssues[165], "#165 is historical context only; it must not be an active blocker/decision owner")

	// Known hard gaps from #156 spike remain explicit.
	assert.Equal(t, "protocol", byID["proto_tool_call_translation"].Class)
	assert.Equal(t, "supported", byID["proto_tool_call_translation"].Fast)
	assert.Equal(t, "supported", byID["proto_tool_call_translation"].FreeCoding)
	assert.Equal(t, "full_managed_path", byID["full_tool_lifecycle_continuation"].Class)
	assert.Equal(t, "blocked", byID["full_tool_lifecycle_continuation"].Fast)
	assert.Equal(t, "blocked", byID["full_tool_lifecycle_continuation"].FreeCoding)

	assert.Equal(t, "blocked", byID["go_codex_router_metadata_propagation"].Fast)
	assert.Equal(t, "blocked", byID["go_codex_router_metadata_propagation"].FreeCoding)
	assert.Equal(t, "unsupported", byID["proto_cancellation"].Fast)
	assert.Equal(t, "unsupported", byID["proto_cancellation"].FreeCoding)
	assert.Equal(t, "lossy", byID["proto_reasoning_fields"].Fast)
	assert.Equal(t, "lossy", byID["proto_reasoning_fields"].FreeCoding)
	assert.Equal(t, "blocked", byID["full_codex_managed_path"].Fast)
	assert.Equal(t, "blocked", byID["full_codex_managed_path"].FreeCoding)
	assert.Equal(t, "blocked", byID["full_no_direct_bypass"].Fast)
	assert.Equal(t, "blocked", byID["full_no_direct_bypass"].FreeCoding)
	assert.Equal(t, "blocked", byID["full_concurrency_isolation"].Fast)
	assert.Equal(t, "blocked", byID["full_concurrency_isolation"].FreeCoding)
	assert.Equal(t, "blocked", byID["full_cancel_no_unsafe_replay"].Fast)
	assert.Equal(t, "blocked", byID["full_cancel_no_unsafe_replay"].FreeCoding)

	// Matrix markdown is generated/checked against JSON (the source of truth).
	markdownRows := parseCompatibilityMatrixMarkdown(t, string(contractDoc))
	require.Len(t, markdownRows, len(matrix.Features), "markdown matrix row count must match JSON")
	for _, f := range matrix.Features {
		row, ok := markdownRows[f.ID]
		require.True(t, ok, "markdown missing feature id %s", f.ID)
		assert.Equal(t, f.Feature, row.Feature, "feature name mismatch for %s", f.ID)
		assert.Equal(t, f.Fast, row.Fast, "fast status mismatch for %s", f.ID)
		assert.Equal(t, f.FreeCoding, row.FreeCoding, "free-coding status mismatch for %s", f.ID)
		assert.Equal(t, f.Upstream, row.Upstream, "upstream mismatch for %s", f.ID)
		assert.Equal(t, f.Evidence, row.Evidence, "evidence mismatch for %s", f.ID)
		assert.Equal(t, f.Class, row.Class, "class mismatch for %s", f.ID)
	}
	for id := range markdownRows {
		require.True(t, seenIDs[id], "markdown has unknown feature id %s", id)
	}

	// No false production-ready claim.
	for _, f := range matrix.Features {
		if f.Class == "full_managed_path" {
			assert.NotEqual(t, "supported", f.Fast)
			assert.NotEqual(t, "supported", f.FreeCoding)
		}
	}
	assert.NotContains(t, string(contractDoc), "Production suitability: GO")
	// #165 remains historical context only (closed hook spike), not an active decision owner.
	assert.Contains(t, string(contractDoc), "#165 is historical Codex Router hook-spike context")
	assert.NotContains(t, string(contractDoc), "| #165 | Adapter integration: request-scoped decision propagation |")
}

type markdownMatrixRow struct {
	Class      string
	Feature    string
	Fast       string
	FreeCoding string
	Upstream   string
	Evidence   []string
}

func parseCompatibilityMatrixMarkdown(t *testing.T, doc string) map[string]markdownMatrixRow {
	t.Helper()
	const (
		begin = "<!-- BEGIN GENERATED COMPATIBILITY MATRIX -->"
		end   = "<!-- END GENERATED COMPATIBILITY MATRIX -->"
	)
	start := strings.Index(doc, begin)
	finish := strings.Index(doc, end)
	require.NotEqual(t, -1, start, "missing matrix begin marker")
	require.NotEqual(t, -1, finish, "missing matrix end marker")
	require.Less(t, start, finish, "matrix markers out of order")
	block := doc[start+len(begin) : finish]

	rows := map[string]markdownMatrixRow{}
	classByTitle := map[string]string{
		"1. Protocol compatibility":          "protocol",
		"2. Provider/model compatibility":    "provider_model",
		"3. Go decision integration":         "go_integration",
		"4. Full managed-path compatibility": "full_managed_path",
	}
	currentClass := ""
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "### ") {
			title := strings.TrimPrefix(line, "### ")
			cls, ok := classByTitle[title]
			require.True(t, ok, "unexpected matrix section %q", title)
			currentClass = cls
			continue
		}
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := splitMarkdownRow(line)
		require.Len(t, cells, 6, "matrix row shape: %s", line)
		id := strings.Trim(strings.TrimSpace(cells[0]), "`")
		require.NotEmpty(t, id)
		require.NotEmpty(t, currentClass, "row before section: %s", line)
		require.NotContains(t, rows, id, "duplicate markdown row %s", id)
		rows[id] = markdownMatrixRow{
			Class:      currentClass,
			Feature:    strings.TrimSpace(cells[1]),
			Fast:       strings.TrimSpace(cells[2]),
			FreeCoding: strings.TrimSpace(cells[3]),
			Upstream:   strings.TrimSpace(cells[4]),
			Evidence:   parseEvidenceCell(cells[5]),
		}
	}
	require.NotEmpty(t, rows, "no markdown matrix rows parsed")
	return rows
}

func splitMarkdownRow(line string) []string {
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	return strings.Split(line, "|")
}

func parseEvidenceCell(cell string) []string {
	cell = strings.TrimSpace(cell)
	if cell == "" || cell == "none" {
		return nil
	}
	parts := strings.Split(cell, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.Trim(p, "`")
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type runtimeCompatMatrixFeature struct {
	ID         string   `json:"id"`
	Class      string   `json:"class"`
	Feature    string   `json:"feature"`
	Fast       string   `json:"fast"`
	FreeCoding string   `json:"free-coding"`
	Upstream   string   `json:"upstream"`
	Evidence   []string `json:"evidence"`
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
