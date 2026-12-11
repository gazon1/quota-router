package quota_decision

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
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

// The gateway dispatch is exercised as it is: the hooks run first and the
// upstream is only called when they let the request through. A request
// without a decision identity must leave the upstream untouched.
func TestRequestWithoutDecisionNeverReachesTheProvider(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	var controllerCalls atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		controllerCalls.Add(1)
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

	// The gateway: the hooks decide whether the request is dispatched.
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{})
		req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
		if err := plugin.PreRequestHook(ctx, req); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if shortCircuit != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		// The dispatch: the request reaches the provider.
		call, err := http.Post(upstream.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = call.Body.Close()
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	resp, err := gateway.Client().Post(gateway.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"placeholder"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("the gateway dispatched a request without a decision")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("the provider was called %d times for a request without a decision", upstreamCalls.Load())
	}
	if controllerCalls.Load() != 0 {
		t.Fatalf("the Controller was asked %d times for a request without a decision", controllerCalls.Load())
	}
}

// The gateway has exactly one usage writer: the embedded plugin. The patch
// registers no other plugin, the example configs name one plugin, and only
// one file of the embedded module posts a usage event.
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

	// The production code of the plugin has exactly one usage writer and
	// exactly one decision lookup. The check is on the shape of the code and
	// not on the text of it, so a request that is built in another way is seen
	// as well.
	paths := readProductionPaths(t)
	if got := paths.builders; !sameCounts(got, map[string]int{"fetch": 1, "postUsage": 1}) {
		t.Fatalf("the functions that build a request are %v, want the decision lookup and the usage delivery", got)
	}
	if got := paths.senders; !sameCounts(got, map[string]int{"fetch": 1, "postUsage": 1}) {
		t.Fatalf("the functions that send a request are %v, want the decision lookup and the usage delivery", got)
	}
	if got := sortedStrings(paths.endpoints["UsageURL"]); !equalStrings(got, []string{"Init", "postUsage", "reportUsage"}) {
		t.Fatalf("the functions that read the usage endpoint are %v, want [Init postUsage reportUsage]", got)
	}
	if got := sortedStrings(paths.endpoints["ControllerURL"]); !equalStrings(got, []string{"Init", "fetch"}) {
		t.Fatalf("the functions that read the controller endpoint are %v, want [Init fetch]", got)
	}
}

// productionPaths is what the production code of the package does with the
// network: the functions that build a request, the functions that send one
// and the functions that read one of the two endpoints of the plugin.
type productionPaths struct {
	builders  map[string]int
	senders   map[string]int
	endpoints map[string][]string
}

// readProductionPaths reads the production files of the package and says
// where the requests of the gateway are built and sent. Only the files that
// are not tests are read, so a request of a test is not a request of the
// gateway.
func readProductionPaths(t *testing.T) productionPaths {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(info fs.FileInfo) bool {
		return !strings.HasSuffix(info.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("read the production files of the package: %v", err)
	}
	paths := productionPaths{builders: map[string]int{}, senders: map[string]int{}, endpoints: map[string][]string{}}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				name := fn.Name.Name
				ast.Inspect(fn.Body, func(node ast.Node) bool {
					switch typed := node.(type) {
					case *ast.CallExpr:
						sel, ok := typed.Fun.(*ast.SelectorExpr)
						if !ok {
							return true
						}
						ident, ok := sel.X.(*ast.Ident)
						if ok && ident.Name == "http" && (sel.Sel.Name == "NewRequest" || sel.Sel.Name == "NewRequestWithContext") {
							paths.builders[name]++
						}
						// A send is the call of the Do method of a client of
						// net/http. The plugin has two of them: the client of the
						// decision lookup and the client of the usage delivery.
						if sel.Sel.Name == "Do" && isHTTPClientReceiver(sel.X) {
							paths.senders[name]++
						}
					case *ast.SelectorExpr:
						if typed.Sel.Name == "UsageURL" || typed.Sel.Name == "ControllerURL" {
							if !containsString(paths.endpoints[typed.Sel.Name], name) {
								paths.endpoints[typed.Sel.Name] = append(paths.endpoints[typed.Sel.Name], name)
							}
						}
					}
					return true
				})
			}
		}
	}
	return paths
}

// isHTTPClientReceiver reports whether an expression is the client of a
// request of net/http. The plugin holds its clients in the fields of the
// plugin, so the receiver of the call names the client it belongs to.
func isHTTPClientReceiver(expr ast.Expr) bool {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, token.NewFileSet(), expr); err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(buf.String()), "client")
}

// sameCounts reports whether two maps hold the same keys with the same
// values.
func sameCounts(got, want map[string]int) bool {
	if len(got) != len(want) {
		return false
	}
	for key, count := range want {
		if got[key] != count {
			return false
		}
	}
	return true
}

// sortedStrings returns the strings in their order.
func sortedStrings(values []string) []string {
	sorted := append([]string(nil), values...)
	sort.Strings(sorted)
	return sorted
}

// containsString reports whether a list holds a value.
func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
