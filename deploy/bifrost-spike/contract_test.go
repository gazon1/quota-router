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
//
// The names also have to survive the hop: the Codex Router refuses to
// forward a header to a generic provider when its name carries a session,
// token, key or credential word, so a transport name that mentions the
// session would be dropped before the gateway ever reads it.
const (
	decisionHeader = "x-qr-did"
	sessionHeader  = "x-qr-sid"
)

// forbiddenTransportHeader is the name pattern of the Codex Router that
// rejects a header on the way to a generic provider. A transport header that
// matches it never reaches the gateway, so the contract is broken even though
// both sides agree on the name.
var forbiddenTransportHeader = regexp.MustCompile(`(?i)(?:^|[-_])(auth|authorization|api[-_]?key|key|token|secret|credential|cookie|password|session|signature)(?:$|[-_])`)

func TestTheTransportHeadersSurviveTheForwardingOfTheRouter(t *testing.T) {
	for _, name := range []string{decisionHeader, sessionHeader} {
		if forbiddenTransportHeader.MatchString(name) {
			t.Fatalf("the transport header %q names a reserved word and the Codex Router would refuse to forward it", name)
		}
	}
}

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
	} {
		require.Contains(t, patchText, want)
	}
	// The hook asks the Controller for the routing decision only. The decision
	// document itself is read by the gateway, which validates it and binds the
	// request to the selected deployment. A second lookup of the same document
	// in the hook would be a second place where the deployment of a decision
	// could be read differently.
	require.NotContains(t, patchText, "/v1/alias/decisions/")
	hookText := string(hook)
	require.NotContains(t, hookText, "/v1/alias/decisions/")
	// The gateway still reads the decision document.
	plugin, err := os.ReadFile("embedded/quota_decision/decision.go")
	require.NoError(t, err)
	require.Contains(t, string(plugin), "/v1/alias/decisions/")
	// The hook must not keep a second identity contract alive: the old names of
	// the transport are gone from the patch.
	require.NotContains(t, patchText, "x-quota-decision-id")
	require.NotContains(t, patchText, "x-quota-session-id")
	// The patch must add the checked-in hook source, not a drifting copy.
	start := strings.Index(patchText, "+++ b/src/quota-router-hook.mjs\n")
	require.NotEqual(t, -1, start)
	section := patchText[start+len("+++ b/src/quota-router-hook.mjs\n"):]
	// The patch holds more than one file, so the section of the hook ends
	// where the next file begins.
	if next := strings.Index(section, "diff --git "); next != -1 {
		section = section[:next]
	}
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

// The decision is one-shot. The gateway consumes it at the Controller before
// the dispatch, so a replayed decision and the loser of a race are refused
// before any provider is called. The consumption is written in exactly one
// place: the router hook asks the Controller for a decision and nothing else.
func TestTheGatewayConsumesTheDecisionAndTheRouterHookDoesNot(t *testing.T) {
	plugin, err := os.ReadFile("embedded/quota_decision/decision.go")
	require.NoError(t, err)
	require.Contains(t, string(plugin), "/consume")
	require.Contains(t, string(plugin), "http.MethodPost")

	hook, err := os.ReadFile("codex-router-hook.mjs")
	require.NoError(t, err)
	require.NotContains(t, string(hook), "/consume")

	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	require.NotContains(t, string(patch), "/consume")
}

// CommandCode's native Responses stream corrupts large tool-echo events for
// the real Codex CLI request. The managed Codex route therefore uses Bifrost's
// Responses-to-Chat adapter for streaming while keeping native non-streaming
// Responses available. The adapter still returns a Responses stream to the CLI.
func TestCommandCodeUsesTheResponsesToChatFallbackForCodexStreaming(t *testing.T) {
	data, err := os.ReadFile("config.commandcode.example.json")
	require.NoError(t, err)
	var cfg struct {
		Providers map[string]struct {
			CustomProviderConfig struct {
				AllowedRequests map[string]bool `json:"allowed_requests"`
			} `json:"custom_provider_config"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.NotEmpty(t, cfg.Providers)
	for name, provider := range cfg.Providers {
		allowed := provider.CustomProviderConfig.AllowedRequests
		require.True(t, allowed["chat_completion_stream"], "%s must allow the Chat stream fallback", name)
		require.False(t, allowed["responses_stream"], "%s must not use the broken native Responses stream", name)
		require.True(t, allowed["responses"], "%s keeps native non-streaming Responses", name)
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

// The Codex CLI sends its session and thread headers with every request. The
// generic provider boundary of the router refuses them, so the managed
// dispatch has to keep them off the upstream request: the identity of the
// decision travels in the transport headers of the hook, not in the session
// headers of the caller.
//
// The filter applies to the managed dispatch only: an unmanaged provider
// keeps the ordinary passthrough of the router, and its headers are not
// changed by this patch. The behaviour of both is proven by the dispatch
// test of the reference hook, which runs the patched dispatch and reads the
// headers of the upstream request.
func TestPatchKeepsTheCallerSessionHeadersOffTheUpstreamRequest(t *testing.T) {
	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	after := patchedFile(string(patch), "src/api-forwarder.mjs")
	for _, name := range []string{"session-id", "session_id", "thread-id", "thread_id"} {
		require.Contains(t, after, `"`+name+`"`, "the patch does not drop the header %q", name)
	}
	require.Contains(t, after, "managedGenericHeaders(")
	require.Contains(t, after, "quotaDecision.managed !== true", "the filter of the headers is not bound to the managed dispatch")
}

// The forwarder asks the Controller for a decision on every dispatch of a
// managed provider, and the Controller binds that decision to one session.
// The pinned router drops the Codex identity headers on the hop to the
// forwarder, so without the forwarding of the patch the forwarder cannot ask
// and every managed request is refused. The identity therefore has to travel
// on that hop, and only on that hop: the upstream request keeps the identity
// of the decision and not the session of the caller.
func TestThePatchCarriesTheSessionIdentityToTheForwarderHop(t *testing.T) {
	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	text := string(patch)
	router := patchedFile(text, "src/router.mjs")
	require.Contains(t, router, "routedSessionIdentityHeaders(")
	require.Contains(t, router, "routedHeaders(routedSessionIdentityHeaders(request, route))")
	forwarder := patchedFile(text, "src/api-forwarder.mjs")
	for _, name := range []string{
		"x-codex-turn-metadata",
		"x-codex-session-id",
		"x-codex-thread-id",
		"session-id",
		"session_id",
		"thread-id",
		"thread_id",
		"x-thread-id",
	} {
		require.Contains(t, router, `"`+name+`"`, "the router does not forward the header %q", name)
		require.Contains(t, forwarder, `"`+name+`"`, "the forwarder does not drop the header %q", name)
	}
}

// The managed dispatch must not open a websocket connection before the
// Controller decided. The identity of the decision travels in the headers of
// an HTTP request, and a websocket handshake has no place for it yet, so a
// managed provider over the websocket transport is refused before the
// connection to the upstream is opened.
func TestThePatchedDispatchDecidesBeforeItOpensAWebsocket(t *testing.T) {
	patch, err := os.ReadFile("codex-router-dynamic-hook.patch")
	require.NoError(t, err)
	after := patchedFile(string(patch), "src/api-forwarder.mjs")
	hookAt := strings.Index(after, "await acquireQuotaDecision(")
	require.NotEqual(t, -1, hookAt, "the patched dispatch does not ask the hook")
	websocketAt := strings.Index(after, "await acquireGenericWebSocketResponses(normalized")
	require.NotEqual(t, -1, websocketAt, "the patched dispatch does not open a websocket")
	require.Less(t, hookAt, websocketAt, "the patched dispatch opens a websocket before it asks the Controller for a decision")
	require.Contains(t, after, "refuseUnsupportedManagedTransport(", "the patched dispatch does not refuse a managed websocket")
}

// The refusal of a managed websocket lives in the hook, so the reference hook
// and the patched router refuse the same transport with the same reason.
func TestTheHookRefusesTheWebsocketOfAManagedProvider(t *testing.T) {
	hook, err := os.ReadFile("codex-router-hook.mjs")
	require.NoError(t, err)
	text := string(hook)
	require.Contains(t, text, "refuseUnsupportedManagedTransport")
	require.Contains(t, text, "does not support the websocket transport for a managed provider")
	// The transport of the provider is read from the provider itself, so the
	// refusal cannot be turned off by the configuration of the hook.
	require.Contains(t, text, `provider?.transport`)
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
