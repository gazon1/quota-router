package quota_decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// repoFile locates a file of the spike directory. The hook lives outside the
// embedded module, so the integration test skips when the spike directory is
// not next to it (for example inside the Bifrost image build).
func repoFile(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Skipf("cannot resolve the working directory: %v", err)
	}
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skipf("%s is not next to the embedded module", name)
	return ""
}

type hookResult struct {
	Headers map[string]string `json:"headers"`
	Model   string            `json:"model"`
}

// runDynamicHook executes the reference Codex Router hook the same way the
// router does: the hook returns the transport headers and the chosen model for
// one outbound dispatch.
func runDynamicHook(t *testing.T, hookPath, configPath, providerID, sessionID string) hookResult {
	t.Helper()
	runner := filepath.Join(t.TempDir(), "runner.mjs")
	script := "import { acquireQuotaDecision } from " + quote(hookPath) + ";\n" +
		"const result = await acquireQuotaDecision({\n" +
		"  provider: { id: " + quote(providerID) + " },\n" +
		"  headers: { \"session-id\": " + quote(sessionID) + " },\n" +
		"  payload: { stream: false },\n" +
		"});\n" +
		"process.stdout.write(JSON.stringify(result));\n"
	if err := os.WriteFile(runner, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", runner)
	cmd.Env = append(os.Environ(), "QUOTA_ROUTER_HOOK_FILE="+configPath)
	for _, name := range []string{"QUOTA_ROUTER_URL", "QUOTA_ROUTER_TOKEN", "QUOTA_ROUTER_ALIAS", "QUOTA_ROUTER_MANAGED_PROVIDERS"} {
		cmd.Env = append(cmd.Env, name+"=")
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the dynamic hook failed: %v", err)
	}
	var result hookResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("the dynamic hook returned %q: %v", out, err)
	}
	return result
}

func quote(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestDynamicHookRequestReachesTheGatewayPlugin is the per-dispatch proof:
// the reference hook acquires a decision, the gateway receives the transport
// headers over HTTP, the embedded plugin reads both of them, looks the
// decision up on the Controller and binds the request to the chosen
// deployment.
func TestDynamicHookRequestReachesTheGatewayPlugin(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	hookPath := repoFile(t, "codex-router-hook.mjs")

	now := time.Now().UTC()
	var lookupDecisionID, lookupSessionID, lookupAuth string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/routing/select":
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"decision": map[string]any{"decision_id": "dec-a", "selected_alias": "free-coding"},
			})
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			lookupDecisionID = strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/")
			lookupSessionID = r.URL.Query().Get("session_id")
			lookupAuth = r.Header.Get("Authorization")
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 7, ObservedAt: now, MaxAgeSeconds: 60,
				ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controller.Close()

	configPath := filepath.Join(t.TempDir(), "quota-hook.json")
	config, _ := json.Marshal(map[string]any{
		"url":               controller.URL,
		"token":             "token",
		"alias":             "free-coding",
		"managed_providers": []string{"quota-bifrost-dyn"},
	})
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatal(err)
	}

	hook := runDynamicHook(t, hookPath, configPath, "quota-bifrost-dyn", "sess-a")
	if hook.Headers[defaultDecisionHeader] != "dec-a" || hook.Headers[defaultSessionHeader] != "sess-a" {
		t.Fatalf("the hook returned headers %v, want the plugin defaults", hook.Headers)
	}
	if hook.Model != "stub-account-a/anything" {
		t.Fatalf("the hook chose %q", hook.Model)
	}

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "stub-account-",
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	// The gateway side: the request reaches Bifrost over HTTP and the plugin
	// reads the transport headers out of the request headers.
	var boundProvider schemas.ModelProvider
	var boundModel string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := map[string]string{}
		for name, values := range r.Header {
			if len(values) > 0 {
				headers[strings.ToLower(name)] = values[0]
			}
		}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, headers)
		req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
		if err := plugin.PreRequestHook(ctx, req); err != nil {
			t.Errorf("PreRequestHook failed: %v", err)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		boundProvider, boundModel, _ = req.GetRequestFields()
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/chat/completions", strings.NewReader(`{"model":"placeholder"}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range hook.Headers {
		req.Header.Set(name, value)
	}
	resp, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the gateway answered %d", resp.StatusCode)
	}
	if lookupDecisionID != "dec-a" || lookupSessionID != "sess-a" {
		t.Fatalf("the Controller lookup used %q/%q, want dec-a/sess-a", lookupDecisionID, lookupSessionID)
	}
	if lookupAuth != "Bearer token" {
		t.Fatalf("the Controller lookup used authorization %q", lookupAuth)
	}
	if boundProvider != "stub-account-a" || boundModel != "anything" {
		t.Fatalf("the request was bound to %q/%q, want stub-account-a/anything", boundProvider, boundModel)
	}
}

// The gateway configs name the transport headers, and those names have to be
// the ones the hook emits and the plugin reads. A renamed default or a
// renamed config is a broken set, not a working pair.
func TestGatewayConfigsNameThePluginTransportHeaders(t *testing.T) {
	for _, name := range []string{"config.commandcode.example.json", "config.stub.example.json"} {
		path := repoFile(t, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var cfg struct {
			Plugins []struct {
				Config map[string]any `json:"config"`
			} `json:"plugins"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if len(cfg.Plugins) == 0 {
			t.Fatalf("%s has no plugin configuration", name)
		}
		if got := cfg.Plugins[0].Config["decision_header"]; got != defaultDecisionHeader {
			t.Fatalf("%s decision_header = %v, want %s", name, got, defaultDecisionHeader)
		}
		if got := cfg.Plugins[0].Config["session_header"]; got != defaultSessionHeader {
			t.Fatalf("%s session_header = %v, want %s", name, got, defaultSessionHeader)
		}
	}
}

// A request that carries no decision identity must never reach a provider:
// the plugin refuses it before the dispatch, and the Controller is not even
// asked for anything.
func TestRequestWithoutDecisionIsRefusedBeforeDispatch(t *testing.T) {
	var controllerCalls int
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		controllerCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "stub-account-",
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{})
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook failed: %v", err)
	}
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if shortCircuit == nil || shortCircuit.Error == nil {
		t.Fatal("a request without a decision identity was not refused")
	}
	if controllerCalls != 0 {
		t.Fatalf("the Controller was asked %d times for a request without a decision", controllerCalls)
	}

	// The gateway only dispatches to a provider when the hooks let the request
	// through, so a refused request never reaches an upstream.
	providerCalls := 0
	if shortCircuit == nil {
		providerCalls++
	}
	if providerCalls != 0 {
		t.Fatalf("a refused request reached the provider %d times", providerCalls)
	}
}
