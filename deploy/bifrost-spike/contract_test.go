package bifrostspike

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The decision identity travels from the Codex Router hook to the embedded
// gateway plugin in two HTTP headers. One pair of names is used on both
// sides, so the reference hook and the gateway config cannot drift apart.
const (
	decisionHeader = "x-quota-decision-id"
	sessionHeader  = "x-quota-session-id"
)

func TestDynamicHookAndBifrostHeadersUseOneContract(t *testing.T) {
	hook, err := os.ReadFile("codex-router-hook.mjs")
	require.NoError(t, err)
	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	patchText := string(patch)
	for _, want := range []string{
		`"` + decisionHeader + `"`,
		`"` + sessionHeader + `"`,
		"quotaDecision.headers",
		"managed_providers",
		"unmanaged_providers",
		"could not determine the session",
		"/v1/routing/select",
		"/v1/alias/decisions/",
	} {
		require.Contains(t, patchText, want)
	}
	// The hook must not keep a second identity contract alive.
	require.NotContains(t, patchText, "x-qr-did")
	require.NotContains(t, patchText, "x-qr-sid")
	// The patch must add the checked-in hook source, not a drifting copy.
	start := strings.Index(patchText, "+++ b/src/quota-router-hook.mjs\n")
	require.NotEqual(t, -1, start)
	section := patchText[start+len("+++ b/src/quota-router-hook.mjs\n"):]
	var added []string
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "+") {
			added = append(added, strings.TrimPrefix(line, "+"))
		}
	}
	require.Equal(t, strings.TrimRight(string(hook), "\n"), strings.TrimRight(strings.Join(added, "\n"), "\n"))

	for _, path := range []string{"config.commandcode.example.json", "config.stub.example.json"} {
		var cfg struct {
			Plugins []struct {
				Config map[string]any `json:"config"`
			} `json:"plugins"`
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &cfg))
		require.NotEmpty(t, cfg.Plugins)
		// The gateway names the transport headers explicitly, so the config says
		// which pair the hook has to emit instead of relying on a default that
		// can change under it.
		require.Equal(t, decisionHeader, cfg.Plugins[0].Config["decision_header"], path)
		require.Equal(t, sessionHeader, cfg.Plugins[0].Config["session_header"], path)
	}
}

// The patch has to hand the transport headers to upstreamHeaders as its extra
// headers argument. A call that only passes them around would leave the
// gateway without the decision identity.
func TestPatchForwardsTheDecisionHeadersToTheUpstreamRequest(t *testing.T) {
	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	text := string(patch)
	after := patchedFile(text, "src/api-forwarder.mjs")
	call := regexp.MustCompile(`(?s)upstreamHeaders\(.*?\)`).FindString(after)
	require.NotEmpty(t, call, "the patch does not call upstreamHeaders")
	require.Contains(t, call, "quotaDecision.headers")
	// upstreamHeaders(requestHeaders, body, apiKey, provider, extraHeaders):
	// the headers are the fifth argument, right after the provider.
	arguments := strings.Split(call, ",")
	require.GreaterOrEqual(t, len(arguments), 5)
	require.Contains(t, arguments[4], "quotaDecision.headers")
}

// patchedFile rebuilds the patched content of one file from the patch hunks:
// context and added lines stay, removed lines go.
func patchedFile(patch, path string) string {
	var out strings.Builder
	inFile := false
	for _, line := range strings.Split(patch, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			inFile = strings.Contains(line, "a/"+path+" ")
			continue
		}
		if !inFile {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ") {
			out.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "+"), " "))
			out.WriteString("\n")
		}
	}
	return out.String()
}

// The managed path must fail closed: a managed provider without a decision
// never reaches its upstream, and the hook has no static session fallback.
func TestHookFailsClosedForManagedProviders(t *testing.T) {
	hook, err := os.ReadFile("codex-router-hook.mjs")
	require.NoError(t, err)
	text := string(hook)
	require.Contains(t, text, "managed_providers")
	require.Contains(t, text, "QUOTA_ROUTER_MANAGED_PROVIDERS")
	require.NotContains(t, text, "QUOTA_ROUTER_SESSION_ID")
	require.NotRegexp(t, regexp.MustCompile(`fileConfig\.session_id`), text)
}

// Only an explicitly unmanaged provider may reach an upstream without a
// Controller decision. A provider that is in neither list is refused before
// the dispatch, so a typo in the configuration cannot open the managed path.
func TestHookClassifiesEveryProviderExplicitly(t *testing.T) {
	hook, err := os.ReadFile("codex-router-hook.mjs")
	require.NoError(t, err)
	text := string(hook)
	require.Contains(t, text, "unmanaged_providers")
	require.Contains(t, text, "QUOTA_ROUTER_UNMANAGED_PROVIDERS")
	require.Contains(t, text, "neither managed nor explicitly unmanaged")

	// The example configuration names both lists, so a deployment starts from
	// a classification instead of discovering it at the first request.
	var cfg struct {
		Managed   []string `json:"managed_providers"`
		Unmanaged []string `json:"unmanaged_providers"`
	}
	data, err := os.ReadFile("codex-router-hook.config.example.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.NotEmpty(t, cfg.Managed)
	require.NotEmpty(t, cfg.Unmanaged)
}
