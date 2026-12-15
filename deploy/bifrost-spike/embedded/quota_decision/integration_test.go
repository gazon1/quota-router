package quota_decision

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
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
}

// runDynamicHook executes the reference Codex Router hook the same way the
// router does: the hook returns the transport headers for one outbound
// dispatch.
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
	// The handler of the Controller runs in another goroutine, so what it
	// saw is published under a lock.
	var lookup struct {
		mu             sync.Mutex
		decision       string
		session        string
		authorize      string
		selects        int
		documents      int
		consumes       int
		consumed       string
		consumeSession string
	}
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/routing/select":
			lookup.mu.Lock()
			lookup.selects++
			lookup.mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"decision": map[string]any{"decision_id": "dec-a", "selected_alias": "free-coding"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			lookup.mu.Lock()
			lookup.consumes++
			lookup.consumed = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/"), "/consume")
			lookup.mu.Unlock()
			session := answerConsumption(w, r, "stub-account-a/anything")
			lookup.mu.Lock()
			lookup.consumeSession = session
			lookup.mu.Unlock()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			lookup.mu.Lock()
			lookup.documents++
			lookup.decision = strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/")
			lookup.session = r.URL.Query().Get("session_id")
			lookup.authorize = r.Header.Get("Authorization")
			lookup.mu.Unlock()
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
	// The hook asks the Controller for the routing decision only. The decision
	// document is read by the gateway plugin, so the hook does not look it up.
	lookup.mu.Lock()
	selects, documents := lookup.selects, lookup.documents
	lookup.mu.Unlock()
	if selects != 1 || documents != 0 {
		t.Fatalf("the hook made %d routing selections and %d decision document lookups, want 1 and 0", selects, documents)
	}

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	// The gateway side: the request reaches Bifrost over HTTP and the plugin
	// reads the transport headers out of the request headers.
	// The handler of the gateway runs in another goroutine, so what the
	// request was bound to is published under a lock.
	var bound struct {
		mu       sync.Mutex
		provider schemas.ModelProvider
		model    string
	}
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
		provider, model, _ := req.GetRequestFields()
		bound.mu.Lock()
		bound.provider, bound.model = provider, model
		bound.mu.Unlock()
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
	lookup.mu.Lock()
	lookupDecisionID, lookupSessionID, lookupAuth := lookup.decision, lookup.session, lookup.authorize
	consumes, consumed, consumeSession := lookup.consumes, lookup.consumed, lookup.consumeSession
	lookup.mu.Unlock()
	if lookupDecisionID != "dec-a" || lookupSessionID != "sess-a" {
		t.Fatalf("the Controller lookup used %q/%q, want dec-a/sess-a", lookupDecisionID, lookupSessionID)
	}
	if consumes != 1 || consumed != "dec-a" {
		t.Fatalf("the Controller was asked to consume %d times, for %q, want 1 for dec-a", consumes, consumed)
	}
	if consumeSession != "sess-a" {
		t.Fatalf("the consumption carried the session %q, want sess-a", consumeSession)
	}
	if lookupAuth != "Bearer token" {
		t.Fatalf("the Controller lookup used authorization %q", lookupAuth)
	}
	bound.mu.Lock()
	boundProvider, boundModel := bound.provider, bound.model
	bound.mu.Unlock()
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
	var controllerCalls atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		controllerCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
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
	if controllerCalls.Load() != 0 {
		t.Fatalf("the Controller was asked %d times for a request without a decision", controllerCalls.Load())
	}
}

// The gateway is the one that dispatches: the plugin is registered in a real
// Bifrost instance, the request goes through the real dispatch path, and the
// provider is called only when the plugin lets the request through. A request
// without a decision identity must leave the upstream untouched, and a
// request with one must reach it exactly once.
func TestTheGatewayDispatchesOnlyTheRequestsThatCarryADecision(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	var controllerCalls atomic.Int32
	var consumptions atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if strings.HasSuffix(r.URL.Path, "/admit") {
				w.Header().Set("content-type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
				return
			}
			consumptions.Add(1)
			answerConsumption(w, r, "openai/gpt-4o")
			return
		}
		controllerCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(decisionDoc{
			DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
			ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
		})
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	// A request that carries a decision reaches the provider exactly once.
	accepted := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	accepted.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(accepted, chatRequest()); bifrostErr != nil {
		t.Fatalf("the request with a decision failed: %v", bifrostErr)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("the provider was called %d times for a request with a decision, want 1", upstreamCalls.Load())
	}

	// A request without a decision identity is refused by the gateway and
	// never reaches the provider.
	refused := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	refused.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{})
	_, bifrostErr := instance.ChatCompletionRequest(refused, chatRequest())
	if bifrostErr == nil {
		t.Fatal("the gateway accepted a request without a decision")
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("the provider was called %d times for a request without a decision, want 1", upstreamCalls.Load())
	}
	if controllerCalls.Load() != 1 {
		t.Fatalf("the Controller was asked %d times for a request without a decision, want 1", controllerCalls.Load())
	}
	if consumptions.Load() != 1 {
		t.Fatalf("the Controller was asked to consume %d times, want 1", consumptions.Load())
	}
}

// gatewayAccount is the account of the gateway in the test: one provider with
// one key, and the address of the upstream that stands for it.
type gatewayAccount struct{ baseURL string }

// A provider that breaks the connection after it received the request leaves
// the work of the provider unknown: it may have served the request and
// billed it, and the tokens may have been produced and lost with the
// connection. The usage event of such an attempt is ambiguous, and it is
// never a failure before the first token, which would claim that the provider
// served nothing.
//
// The proof is the real path: the request goes through the real gateway, the
// upstream reads it in full and closes the connection without an answer, and
// the event that reaches the Controller says what is known.
func TestTheGatewayReportsABrokenConnectionAsAmbiguous(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		// The request arrives in full, and the answer never comes.
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) == 0 {
			t.Errorf("the upstream read %d bytes of the request: %v", len(body), err)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the upstream cannot take the connection over")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("the upstream did not take the connection over: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()

	// The Controller answers the lookup of the decision and records the usage
	// event of the attempt. The handler runs in another goroutine, so what it
	// saw is published under a lock.
	var events struct {
		mu      sync.Mutex
		payload []map[string]any
	}
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			answerConsumption(w, r, "openai/gpt-4o")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
		case r.URL.Path == "/v1/usage":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			events.mu.Lock()
			events.payload = append(events.payload, payload)
			events.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
	}

	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest()); bifrostErr == nil {
		t.Fatal("the gateway reported a success for a request whose provider broke the connection")
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("the provider was called %d times, want 1", upstreamCalls.Load())
	}

	events.mu.Lock()
	payloads := append([]map[string]any(nil), events.payload...)
	events.mu.Unlock()
	if len(payloads) != 1 {
		t.Fatalf("usage events = %d, want 1: %v", len(payloads), payloads)
	}
	event := payloads[0]
	if event["outcome"] != outcomeAmbiguous {
		t.Fatalf("the outcome of the event is %v, want %s: %v", event["outcome"], outcomeAmbiguous, event)
	}
	if event["error_class"] != classNetwork {
		t.Fatalf("the error class of the event is %v, want %s: %v", event["error_class"], classNetwork, event)
	}
	if event["request_id"] == nil || event["decision_id"] != "dec-a" {
		t.Fatalf("the event is not the event of the request: %v", event)
	}
}

func (a *gatewayAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI}, nil
}

func (a *gatewayAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{Value: *schemas.NewSecretVar("test-key"), Models: []string{"*"}, Weight: 1.0}}, nil
}

func (a *gatewayAccount) GetConfigForProvider(schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	return &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: a.baseURL}}, nil
}

// chatRequest is the request the gateway sends in the test.
func chatRequest() *schemas.BifrostChatRequest {
	text := "hello"
	return &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
	}
}

// The gateway has exactly one usage writer: the embedded plugin. The patch
// registers no other plugin, the example configs name one plugin, and the
// plugin of the deployment is the only one that posts a usage event.
func TestGatewayHasExactlyOneUsageWriter(t *testing.T) {
	patch, err := os.ReadFile(repoFile(t, "plugins.patch"))
	if err != nil {
		t.Fatalf("read plugins.patch: %v", err)
	}
	if got := strings.Count(string(patch), "quota_decision.PluginName:"); got != 1 {
		t.Fatalf("the patch registers %d plugins, want 1", got)
	}
	if !strings.Contains(string(patch), "case quota_decision.PluginName:") {
		t.Fatal("the patch does not register the quota-decision plugin")
	}

	for _, name := range []string{"config.stub.example.json", "config.commandcode.example.json"} {
		data, err := os.ReadFile(repoFile(t, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var cfg struct {
			Plugins []struct {
				Name   string         `json:"name"`
				Config map[string]any `json:"config"`
			} `json:"plugins"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if len(cfg.Plugins) != 1 {
			t.Fatalf("%s configures %d plugins, want 1", name, len(cfg.Plugins))
		}
		if cfg.Plugins[0].Name != PluginName {
			t.Fatalf("%s configures the plugin %q, want %q", name, cfg.Plugins[0].Name, PluginName)
		}
		if usage, _ := cfg.Plugins[0].Config["usage_url"].(string); usage == "" {
			t.Fatalf("%s has no usage endpoint", name)
		}
	}
}

// The lookup of the decision and the delivery of the usage are two places of
// the gateway that talk to the network, and they are not the same place: a
// request that is bound to a deployment does not report a usage event, and
// the lookup of the decision never writes one. The proof is the behaviour:
// the lookup of the decision is executed, and the usage endpoint of the
// plugin stays untouched.
func TestTheLookupOfTheDecisionDoesNotWriteAUsageEvent(t *testing.T) {
	var usageCalls atomic.Int32
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		usageCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer usage.Close()

	var lookups atomic.Int32
	var consumptions atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if strings.HasSuffix(r.URL.Path, "/admit") {
				w.Header().Set("content-type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
				return
			}
			consumptions.Add(1)
			answerConsumption(w, r, "openai/gpt-4o")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/") {
			lookups.Add(1)
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: usage.URL, AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "openai", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("the lookup of the decision failed: %v", err)
	}
	if lookups.Load() != 1 {
		t.Fatalf("the Controller was asked %d times for a decision, want 1", lookups.Load())
	}
	if consumptions.Load() != 1 {
		t.Fatalf("the Controller was asked to consume %d times, want 1", consumptions.Load())
	}
	if usageCalls.Load() != 0 {
		t.Fatalf("the lookup of the decision wrote %d usage events, want 0", usageCalls.Load())
	}
}

// Admission is the last gate before an upstream dispatch: every refusal of
// the Controller leaves the provider untouched.
func TestAdmissionFailureBlocksDispatch(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		sleep     time.Duration
		wantCalls int
		wantErr   bool
	}{
		{"admitted", http.StatusOK, `{"admitted":true,"reason":"","reset_at":"2026-12-12T00:00:00Z"}`, 0, 1, false},
		{"budget exhausted", http.StatusTooManyRequests, `{"admitted":false,"reason":"provider_daily_limit","scope":"provider","reset_at":"2026-12-12T00:00:00Z"}`, 0, 0, true},
		{"replayed decision", http.StatusConflict, `{"error":"decision already consumed"}`, 0, 0, true},
		{"controller unavailable", http.StatusServiceUnavailable, `{"error":"budget admission unavailable"}`, 0, 0, true},
		{"malformed admitted field", http.StatusOK, `{"admitted":false}`, 0, 0, true},
		{"empty success body", http.StatusOK, `{}`, 0, 0, true},
		{"timeout", http.StatusOK, `{"admitted":true,"reason":"","reset_at":"2026-12-12T00:00:00Z"}`, 200 * time.Millisecond, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamCalls.Add(1)
				w.Header().Set("content-type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
			}))
			defer upstream.Close()

			controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume") {
					answerConsumption(w, r, "openai/gpt-4o")
					return
				}
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit") {
					if tc.sleep > 0 {
						time.Sleep(tc.sleep)
					}
					w.Header().Set("content-type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				if strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/") {
					w.Header().Set("content-type", "application/json")
					_ = json.NewEncoder(w).Encode(decisionDoc{
						DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
						ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer controller.Close()

			plugin := &Plugin{
				cfg: Config{
					ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
					DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader,
					TimeoutSeconds: 0.05,
				},
				client: &http.Client{Timeout: 50 * time.Millisecond},
			}

			instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
				Account:    &gatewayAccount{baseURL: upstream.URL},
				LLMPlugins: []schemas.LLMPlugin{plugin},
			})
			if err != nil {
				t.Fatalf("the gateway did not start: %v", err)
			}
			defer instance.Shutdown()

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
				defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
			})
			_, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest())
			if tc.wantErr && bifrostErr == nil {
				t.Fatal("the gateway accepted a request whose admission failed")
			}
			if !tc.wantErr && bifrostErr != nil {
				t.Fatalf("the gateway rejected an admitted request: %v", bifrostErr)
			}
			if got := int(upstreamCalls.Load()); got != tc.wantCalls {
				t.Fatalf("upstream calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

// A repeated hook on the same request context does not create a second
// admission or a second upstream dispatch.
func TestRepeatedHookUsesOneAdmission(t *testing.T) {
	var admissions atomic.Int32
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume") {
			answerConsumption(w, r, "openai/gpt-4o")
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit") {
			admissions.Add(1)
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": "2026-12-12T00:00:00Z"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/") {
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "openai", Model: "placeholder"}}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := plugin.PreRequestHook(ctx, req); err != nil {
		t.Fatal(err)
	}
	// The admission of the attempt happens right before the dispatch, so the
	// repeated hook of the request did not charge the budget yet.
	if admissions.Load() != 0 {
		t.Fatalf("admissions = %d, want 0 before the dispatch", admissions.Load())
	}
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil || shortCircuit != nil {
		t.Fatalf("request was not admitted: %v", shortCircuit)
	}
	if admissions.Load() != 1 {
		t.Fatalf("admissions = %d, want 1", admissions.Load())
	}
	// A second attempt of the same request is refused: one decision never
	// spends two admissions.
	if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit == nil {
		t.Fatalf("the second attempt was not refused: %v (%v)", err, shortCircuit)
	}
	if admissions.Load() != 1 {
		t.Fatalf("admissions = %d, want 1: the second attempt must not be admitted", admissions.Load())
	}
	// The hook itself does not dispatch; the count proves only that the
	// repeated hook did not create a second admission.
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls.Load())
	}
}

// The admission attempt identity is the same identity that reaches the usage
// event, so a charged slot can be reconciled with its observation.
//
// The proof is the production path: a real request through the real gateway,
// the durable spool of the events and the background flusher that delivers
// them. A plugin without a spool would send the event straight to the
// Controller and would prove nothing about the reservation, the arming and
// the commit of an attempt.
func TestAdmissionAttemptIDMatchesUsageEvent(t *testing.T) {
	spool := t.TempDir()

	var upstreamCalls atomic.Int32
	// The provider is called after the reservation and the arming of the
	// attempt, so the spool holds an armed reservation while the request is
	// in flight.
	var dispatchState string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		dispatchState = reservationStateOf(t, spool)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`))
	}))
	defer upstream.Close()

	var mu sync.Mutex
	var admissionIDs []string
	// The Controller is asked to charge the attempt after the reservation of
	// the attempt is on the disk: the attempt is recorded before it is
	// charged.
	var admissionState string
	delivered := make(chan map[string]any, 8)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			answerConsumption(w, r, "openai/gpt-4o")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			var body struct {
				AttemptID string `json:"attempt_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			admissionState = reservationStateOf(t, spool)
			mu.Lock()
			admissionIDs = append(admissionIDs, body.AttemptID)
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": "2026-12-12T00:00:00Z"})
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
		case r.URL.Path == "/v1/usage":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			delivered <- payload
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controller.Close()

	// The plugin is built the production way: the durable spool is opened and
	// the background flusher is started, so the event of the attempt is
	// spooled by the callback of the request and delivered by the flusher.
	gateway := newGatewayWithSpool(t, spool, controller.URL, controller.URL+"/v1/usage")
	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{gateway},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest()); bifrostErr != nil {
		t.Fatalf("request failed: %v", bifrostErr)
	}

	// The delivery is waited for, not slept for: the event arrives, or the
	// test fails with the reason.
	event := waitForDelivery(t, delivered)

	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", upstreamCalls.Load())
	}
	if admissionState != reservationStateReserved {
		t.Fatalf("the reservation was %q at the admission, want %q: the attempt is not recorded before it is charged",
			admissionState, reservationStateReserved)
	}
	if dispatchState != reservationStateArmed {
		t.Fatalf("the reservation was %q at the dispatch, want %q: the attempt is not armed before the provider is called",
			dispatchState, reservationStateArmed)
	}
	mu.Lock()
	admissions := append([]string(nil), admissionIDs...)
	mu.Unlock()
	if len(admissions) != 1 || admissions[0] == "" {
		t.Fatalf("admissions = %v, want one attempt id", admissions)
	}
	if event["attempt_id"] != admissions[0] {
		t.Fatalf("the event carries the attempt id %v, the admission charged %q", event["attempt_id"], admissions[0])
	}
	// The wire form of the event is the form the Controller reads.
	if event["request_id"] == nil || event["request_id"] == "" {
		t.Fatalf("the event has no request id: %v", event)
	}
	if attempt, ok := event["attempt"].(float64); !ok || attempt != 1 {
		t.Fatalf("the attempt of the event is %v, want 1: %v", event["attempt"], event)
	}
	if event["decision_id"] != "dec-a" {
		t.Fatalf("the event names the decision %v, want dec-a: %v", event["decision_id"], event)
	}
	if event["outcome"] != outcomeSuccess {
		t.Fatalf("the outcome of the event is %v, want %s: %v", event["outcome"], outcomeSuccess, event)
	}
	if event["source"] != "bifrost.quota_decision" || event["provider"] != "openai" || event["model"] != "gpt-4o" {
		t.Fatalf("the event does not name the gateway that produced it: %v", event)
	}
	if event["input_tokens"] != float64(11) || event["output_tokens"] != float64(7) {
		t.Fatalf("the event does not carry the tokens of the attempt: %v", event)
	}
	// The event the gateway wrote carries the fields the contract of the
	// repository names, so the Controller reads the form both sides agreed
	// on. The fixture is not compared with itself: the event is the one the
	// gateway wrote.
	want := contractFieldNames(t)
	got := []string{}
	for name := range event {
		got = append(got, name)
	}
	sort.Strings(got)
	if !sameFields(got, want) {
		t.Fatalf("the fields of the event are %v, the contract names %v", got, want)
	}

	// The delivery emptied the spool: the event is not kept twice.
	waitForCondition(t, "the spool to be empty", func() bool {
		pending, _ := gateway.outbox.counts()
		return pending == 0 && spoolRecords(spool) == 0
	})
}

// The event of an attempt the Controller did not accept stays in the durable
// spool. A gateway that restarts and opens the same spool recovers the event
// and delivers it again, with the identity of the attempt it was committed
// with: the redelivery is not a new attempt and it does not reach a provider
// again.
func TestTheUndeliveredEventIsDeliveredAfterTheRestartWithTheSameIdentity(t *testing.T) {
	spool := t.TempDir()

	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	var mu sync.Mutex
	var admissionIDs []string
	// The Controller refuses the usage at first: the event stays in the spool
	// of the gateway.
	var accepting atomic.Bool
	var refused atomic.Int32
	delivered := make(chan map[string]any, 8)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			answerConsumption(w, r, "openai/gpt-4o")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			var body struct {
				AttemptID string `json:"attempt_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			admissionIDs = append(admissionIDs, body.AttemptID)
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": "2026-12-12T00:00:00Z"})
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
		case r.URL.Path == "/v1/usage":
			if !accepting.Load() {
				refused.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			delivered <- payload
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controller.Close()

	// The first gateway: the request is served, and the event of the attempt
	// stays in the spool because the Controller refuses it.
	gateway := newGatewayWithSpool(t, spool, controller.URL, controller.URL+"/v1/usage")
	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{gateway},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest()); bifrostErr != nil {
		t.Fatalf("request failed: %v", bifrostErr)
	}
	waitForCondition(t, "the Controller to refuse the event", func() bool { return refused.Load() > 0 })
	waitForCondition(t, "the event to stay in the spool", func() bool {
		pending, _ := gateway.outbox.counts()
		return pending == 1
	})

	// The gateway stops with the event on the disk.
	instance.Shutdown()
	if err := gateway.Cleanup(); err != nil {
		t.Fatalf("the gateway did not stop: %v", err)
	}

	// The Controller accepts the usage now, and the gateway starts again with
	// the same spool.
	accepting.Store(true)
	restarted := newGatewayWithSpool(t, spool, controller.URL, controller.URL+"/v1/usage")
	restartedInstance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{restarted},
	})
	if err != nil {
		t.Fatalf("the gateway did not start again: %v", err)
	}
	defer restartedInstance.Shutdown()

	event := waitForDelivery(t, delivered)
	mu.Lock()
	admissions := append([]string(nil), admissionIDs...)
	mu.Unlock()
	if len(admissions) != 1 || admissions[0] == "" {
		t.Fatalf("admissions = %v, want one attempt id", admissions)
	}
	if event["attempt_id"] != admissions[0] {
		t.Fatalf("the redelivered event carries the attempt id %v, the admission charged %q", event["attempt_id"], admissions[0])
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1: the restart of the gateway must not reach a provider again", upstreamCalls.Load())
	}
	waitForCondition(t, "the spool to be empty", func() bool {
		pending, _ := restarted.outbox.counts()
		return pending == 0 && spoolRecords(spool) == 0
	})
}

// newGatewayWithSpool builds the embedded hook the production way: the
// durable spool is opened, the status of the spool is written and the
// background flusher is started. The event of an attempt is spooled by the
// callback of the request and delivered by the flusher.
func newGatewayWithSpool(t *testing.T, spool string, controllerURL string, usageURL string) *Plugin {
	t.Helper()
	plugin, err := Init(map[string]any{
		"controller_url":              controllerURL,
		"controller_token":            "token",
		"provider_instances":          []string{"openai"},
		"usage_url":                   usageURL,
		"allow_unauthenticated_usage": true,
		"usage_outbox_path":           spool,
		"usage_outbox_max_events":     100,
		"usage_outbox_max_bytes":      1 << 20,
		"usage_outbox_flush_seconds":  0.2,
	})
	if err != nil {
		t.Fatalf("the plugin did not start: %v", err)
	}
	gateway, ok := plugin.(*Plugin)
	if !ok {
		t.Fatal("the plugin is not the embedded hook")
	}
	return gateway
}

// reservationStateOf reads the state of the reservation of the spool, if the
// spool holds one. It observes the transitions of an attempt from the
// outside, while the request is in flight.
func reservationStateOf(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Errorf("read the spool: %v", err)
		return ""
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), resvPrefix) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Errorf("read the reservation: %v", err)
			return ""
		}
		var reservation usageReservation
		if err := json.Unmarshal(raw, &reservation); err != nil {
			t.Errorf("parse the reservation: %v", err)
			return ""
		}
		return reservation.State
	}
	return ""
}

// spoolRecords counts the records of the spool: the events, the reservations
// and the dead letters. The status of the spool is not a record of an
// attempt.
func spoolRecords(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		for _, prefix := range []string{eventPrefix, resvPrefix, deadPrefix} {
			if strings.HasPrefix(entry.Name(), prefix) {
				count++
				break
			}
		}
	}
	return count
}

// waitForDelivery waits for the delivery of a usage event. The wait is
// bounded and it ends when the event arrives.
func waitForDelivery(t *testing.T, delivered chan map[string]any) map[string]any {
	t.Helper()
	select {
	case event := <-delivered:
		return event
	case <-time.After(30 * time.Second):
		t.Fatal("the usage event was not delivered")
		return nil
	}
}

// waitForCondition waits for a condition to hold. The wait is bounded and it
// ends when the condition holds, so the test does not sleep for a fixed time
// and hope.
func waitForCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if condition() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the %s did not happen in time", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// contractFieldNames reads the names of the fields of the wire form of the
// usage event. The file is the contract between the gateway and the
// Controller, and both sides are proved against it.
func contractFieldNames(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(usageEventContractFile(t))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var document struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	if len(document.Events) == 0 {
		t.Fatal("the contract names no event")
	}
	names := []string{}
	for name := range document.Events[0] {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// sameFields says whether two lists of field names are the same list.
func sameFields(got []string, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// A lost admission response after the slot is fixed must not be retried with
// a new attempt identity and must not reach the provider.
func TestLostAdmissionResponseStaysCharged(t *testing.T) {
	var upstreamCalls atomic.Int32
	var admissionIDs []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
	}))
	defer upstream.Close()

	consumed := map[string]bool{}
	var cmu sync.Mutex
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/"), "/consume")
			cmu.Lock()
			already := consumed[id]
			if !already {
				consumed[id] = true
			}
			cmu.Unlock()
			if already {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"decision already consumed"}`))
				return
			}
			answerConsumption(w, r, "openai/gpt-4o")
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit") {
			var body struct {
				AttemptID string `json:"attempt_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			admissionIDs = append(admissionIDs, body.AttemptID)
			mu.Unlock()
			// Record the admission, then drop the connection before answering.
			time.Sleep(200 * time.Millisecond)
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, _ := hj.Hijack()
				conn.Close()
				return
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/") {
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader,
			TimeoutSeconds: 0.05,
		},
		client: &http.Client{Timeout: 50 * time.Millisecond},
	}

	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest()); bifrostErr == nil {
		t.Fatal("the gateway accepted a request whose admission response was lost")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls.Load())
	}
	mu.Lock()
	if len(admissionIDs) != 1 {
		mu.Unlock()
		t.Fatalf("admissions = %d, want 1", len(admissionIDs))
	}
	lostID := admissionIDs[0]
	mu.Unlock()

	// Reusing the same decision cannot create a second admission or dispatch.
	controller2Calls := 0
	_ = controller2Calls
	ctx2 := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	if _, bifrostErr := instance.ChatCompletionRequest(ctx2, chatRequest()); bifrostErr == nil {
		t.Fatal("the gateway accepted a replayed decision")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls.Load())
	}
	mu.Lock()
	if len(admissionIDs) != 1 || admissionIDs[0] != lostID {
		mu.Unlock()
		t.Fatalf("admission ids = %v, want one unchanged %s", admissionIDs, lostID)
	}
	mu.Unlock()
}

// The daily budget counts admitted attempts, not provider calls. If the
// durable arming fails after a successful admission, the gateway refuses the
// dispatch and releases the reservation, but the admission remains charged by
// policy. The test records the attempt identity so the semantics cannot change
// silently.
func TestAnArmingFailureAfterAdmissionLeavesTheAdmittedAttemptCharged(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
	}))
	defer upstream.Close()

	var admissionIDs []string
	var refundCalls atomic.Int32
	var mu sync.Mutex
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume"):
			answerConsumption(w, r, "openai/gpt-4o")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit"):
			var body struct {
				AttemptID string `json:"attempt_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			admissionIDs = append(admissionIDs, body.AttemptID)
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": "2026-12-12T00:00:00Z"})
		case strings.Contains(r.URL.Path, "refund") || strings.Contains(r.URL.Path, "release-admission"):
			refundCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: "dec-a", SessionID: "sess-a",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controller.Close()

	dir := t.TempDir()
	fs := &faultFS{rules: []*faultRule{
		// Intent write and armed write flush. The intent unlink is visible,
		// then its directory flush fails.
		{op: "syncDir", err: os.ErrPermission, skip: 2},
		{op: "write", targetPrefix: armFailedPrefix, err: os.ErrPermission, sticky: true},
		{op: "write", targetPrefix: resvPrefix, err: os.ErrPermission, skip: 1, sticky: true},
	}}
	outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
			UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
		},
		client: controller.Client(),
		outbox: outbox,
	}
	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a",
	})
	fs.armed = true
	_, bifrostErr := instance.ChatCompletionRequest(ctx, chatRequest())
	if bifrostErr == nil {
		t.Fatal("the gateway dispatched a request whose arming failed")
	}
	if message := bifrostErr.Error.Message; !strings.Contains(message, "admission policy may count") {
		t.Fatalf("error = %q, want the documented admission policy", message)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls.Load())
	}
	mu.Lock()
	if len(admissionIDs) != 1 || admissionIDs[0] == "" {
		mu.Unlock()
		t.Fatalf("admission ids = %v, want one charged attempt", admissionIDs)
	}
	admitted := admissionIDs[0]
	mu.Unlock()
	if refundCalls.Load() != 0 {
		t.Fatalf("refund calls = %d, want 0: the policy counts admitted attempts", refundCalls.Load())
	}
	if state := outbox.status(); state.Pending != 0 {
		t.Fatalf("pending = %d, want 0: no provider was called", state.Pending)
	}
	reopened, err := openUsageOutbox(dir, 10, 1<<20)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if events := reopened.events(); len(events) != 0 {
		t.Fatalf("events = %d, want 0: the admitted attempt was not dispatched", len(events))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(admissionIDs) != 1 || admissionIDs[0] != admitted {
		t.Fatalf("admission ids = %v, want the same charged identity %s", admissionIDs, admitted)
	}
}

// Concurrent Bifrost requests share one atomic admission gate.
func TestConcurrentAdmissionThroughHook(t *testing.T) {
	const limit = 2
	var upstreamCalls atomic.Int32
	var admissionIDs []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/consume") {
			answerConsumption(w, r, "openai/gpt-4o")
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/admit") {
			var body struct {
				AttemptID string `json:"attempt_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if len(admissionIDs) < limit {
				admissionIDs = append(admissionIDs, body.AttemptID)
				ok := true
				mu.Unlock()
				w.Header().Set("content-type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"admitted": ok, "reason": "", "reset_at": "2026-12-12T00:00:00Z"})
				return
			}
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"admitted": false, "reason": "provider_daily_limit", "scope": "provider", "reset_at": "2026-12-12T00:00:00Z"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/alias/decisions/") {
			id := strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/")
			id = strings.TrimSuffix(id, "/anything")
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "openai/gpt-4o", DecisionID: id, SessionID: r.URL.Query().Get("session_id"),
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer controller.Close()

	plugin := &Plugin{
		cfg: Config{
			ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"openai"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: controller.Client(),
	}

	instance, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &gatewayAccount{baseURL: upstream.URL},
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if err != nil {
		t.Fatalf("the gateway did not start: %v", err)
	}
	defer instance.Shutdown()

	const n = 5
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dec := "dec-" + string(rune('a'+i))
			sess := "sess-" + string(rune('a'+i))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
				defaultDecisionHeader: dec, defaultSessionHeader: sess,
			})
			_, _ = instance.ChatCompletionRequest(ctx, chatRequest())
		}(i)
	}
	wg.Wait()

	if got := int(upstreamCalls.Load()); got != limit {
		t.Fatalf("upstream calls = %d, want %d", got, limit)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(admissionIDs) != limit {
		t.Fatalf("admissions = %d, want %d", len(admissionIDs), limit)
	}
}
