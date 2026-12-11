//go:build e2e

// The Codex Router hook against the real gateway: the router asks the
// controller for one decision per dispatch, carries that decision to
// LiteLLM, and the alias-slice plugin enforces the deployment the decision
// names. A substituted decision identity is refused before the provider is
// called.
package alias_e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

const (
	hookControllerToken = "codex-router-hook-controller-token"
	hookRouterKey       = "codex-router-hook-internal-key-with-sufficient-length"
	hookAlias           = "managed"
	// The decision names the second deployment, so a gateway that follows its
	// own order instead of the decision is visible in the provider lanes.
	hookChosenDeployment = "openai/slice-upstream-b"
	hookOtherDeployment  = "openai/slice-upstream-a"
)

func TestCodexRouterHookEnforcesTheDecisionAtTheGateway(t *testing.T) {
	src := os.Getenv("CODEX_ROUTER_SRC")
	if src == "" {
		t.Skip("CODEX_ROUTER_SRC is not set: the Codex Router revision that carries the hook is not checked out")
	}
	if _, err := os.Stat(filepath.Join(src, "src", "quota-router-hook.mjs")); err != nil {
		t.Fatalf("the Codex Router revision does not carry the quota-router hook: %v", err)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required: %v", err)
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Fatalf("pinned LiteLLM image is required: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node is required: the Codex Router forwarder cannot run: %v", err)
	}

	provider := &stub{lanes: map[string]int{}}
	providerServer := httptest.NewServer(http.HandlerFunc(provider.handler))
	defer providerServer.Close()

	controllerURL, controller, decisions := startManagedController(t)
	gateway := startManagedProxy(t, controllerURL, providerServer.URL)
	proxyURL := gateway.url
	router := startHookRouter(t, src, controllerURL, proxyURL)

	// The dispatch through the router reaches the deployment the decision
	// names, not the one the gateway lists first.
	session := "hook-session-1"
	status, body := routerChat(t, router, session)
	if status != http.StatusOK {
		t.Fatalf("the dispatch through the router = %d: %s", status, body)
	}
	if !strings.Contains(body, "pong-b") {
		t.Fatalf("the dispatch reached the wrong deployment: %s", body)
	}
	calls := provider.snapshot()
	if calls["b"] != 1 || calls["a"] != 0 {
		t.Fatalf("upstream calls after the dispatch = %+v, want a=0 b=1", calls)
	}

	records := decisions(t)
	if len(records) != 1 {
		t.Fatalf("controller decisions after the dispatch = %d, want 1", len(records))
	}
	decisionID := records[0].DecisionID
	if decisionID == "" {
		t.Fatal("the controller decision carries no decision id")
	}
	if records[0].SelectedDeployment != hookChosenDeployment {
		t.Fatalf("the controller chose %q, want %q", records[0].SelectedDeployment, hookChosenDeployment)
	}

	// The decision of a dispatch is used once. A replay of the same decision
	// and session is refused before the provider is called.
	before := provider.snapshot()
	assertGatewayFailure(t, proxyURL, map[string]any{
		"decision_id": decisionID,
		"session_id":  session,
	})
	assertNoNewCalls(t, provider, before, "a replayed decision")
	assertConsumptions(t, controller, 1, "the dispatch of the router")

	// A decision of another session is refused before the provider is called.
	assertGatewayFailure(t, proxyURL, map[string]any{
		"decision_id": decisionID,
		"session_id":  "hook-session-2",
	})
	assertNoNewCalls(t, provider, before, "a decision of another session")

	// An unknown decision id is refused before the provider is called.
	assertGatewayFailure(t, proxyURL, map[string]any{
		"decision_id": "dec-unknown",
		"session_id":  session,
	})
	assertNoNewCalls(t, provider, before, "an unknown decision")

	// A request without a decision is refused before the provider is called.
	assertGatewayFailure(t, proxyURL, nil)
	assertNoNewCalls(t, provider, before, "a request without a decision")

	// The record of the consumption lives in the controller, so a restarted
	// gateway does not forget it: the replay is refused again, and no provider
	// is called.
	gateway.stop()
	restarted := startManagedProxy(t, controllerURL, providerServer.URL)
	assertGatewayFailure(t, restarted.url, map[string]any{
		"decision_id": decisionID,
		"session_id":  session,
	})
	assertNoNewCalls(t, provider, before, "a replayed decision after a restart of the gateway")
	assertConsumptions(t, controller, 1, "the replay after a restart of the gateway")

	// A second gateway process shares the record: it cannot consume the
	// decision the first one consumed.
	second := startManagedProxy(t, controllerURL, providerServer.URL)
	assertGatewayFailure(t, second.url, map[string]any{
		"decision_id": decisionID,
		"session_id":  session,
	})
	assertNoNewCalls(t, provider, before, "a replayed decision at a second gateway")
	assertConsumptions(t, controller, 1, "the replay at a second gateway")

	// One decision serves one dispatch: of two gateways that present the same
	// decision at the same time, exactly one wins and only its request
	// reaches the provider.
	seedDecision(t, controller, "dec-concurrent", "hook-session-3")
	before = provider.snapshot()
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		success int
	)
	for _, url := range []string{restarted.url, second.url} {
		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			status, body := gatewayChat(t, url, map[string]any{
				"decision_id": "dec-concurrent",
				"session_id":  "hook-session-3",
			})
			mu.Lock()
			defer mu.Unlock()
			if status == http.StatusOK {
				success++
				return
			}
			t.Logf("the losing gateway answered %d: %s", status, body)
		}(url)
	}
	wg.Wait()
	calls = provider.snapshot()
	if calls["b"]-before["b"] != 1 || calls["a"]-before["a"] != 0 {
		t.Fatalf("upstream calls after the concurrent dispatches = %+v, want one more call at b and none at a", calls)
	}
	if success != 1 {
		t.Fatalf("the concurrent dispatches that succeeded = %d, want 1", success)
	}
	assertConsumptions(t, controller, 2, "the concurrent dispatches")

	// A stale decision is refused before the provider is called: it cannot be
	// consumed and it cannot be used.
	seedDecision(t, controller, "dec-stale", "hook-session-4", time.Now().UTC().Add(-4*time.Hour))
	before = provider.snapshot()
	assertGatewayFailure(t, second.url, map[string]any{
		"decision_id": "dec-stale",
		"session_id":  "hook-session-4",
	})
	assertNoNewCalls(t, provider, before, "a stale decision")
	assertConsumptions(t, controller, 2, "the stale decision")
}

// startManagedController starts the real controller with one managed alias.
func startManagedController(t *testing.T) (string, *store.Store, func(*testing.T) []store.RoutingDecisionRecord) {
	t.Helper()
	s, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "hook.db"), BusyTimeout: 5 * time.Second}, slog.Default())
	if err != nil {
		t.Fatalf("open controller store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate controller store: %v", err)
	}
	now := time.Now().UTC()
	limit, remaining := 100.0, 80.0
	if err := s.SavePollResult(context.Background(), store.PollResult{
		Provider: "openai",
		Snapshot: store.QuotaSnapshot{
			Provider: "openai", State: store.QuotaAvailable, Source: "e2e", Confidence: store.Reported,
			ObservedAt: now,
			Windows:    []store.QuotaWindow{{Window: "requests", Limit: &limit, Remaining: &remaining}},
		},
		Health:      store.HealthRecord{Provider: "openai", State: store.Healthy, ObservedAt: now},
		AttemptedAt: now,
		SuccessAt:   &now,
	}); err != nil {
		t.Fatalf("seed controller state: %v", err)
	}

	cfg := config.Default()
	on := true
	cfg.Routing.Mode = settings.RoutingModeActive
	// The proof seeds the provider state itself. A poll cycle must not
	// overwrite it while the pinned gateway boots.
	cfg.Polling.Interval = time.Hour
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		hookAlias: {Model: hookChosenDeployment, Deployment: hookChosenDeployment, Enabled: &on},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"openai": {Priority: 1, Models: map[string]int{hookAlias: 1}},
	}
	srv := server.New(nil, server.Options{Config: cfg, AuthToken: hookControllerToken, Store: s, Usage: s})
	t.Cleanup(srv.Close)
	httpServer := httptest.NewServer(srv.Handler())
	t.Cleanup(httpServer.Close)
	return httpServer.URL, s, func(t *testing.T) []store.RoutingDecisionRecord {
		t.Helper()
		records, err := s.LatestRoutingDecisions(context.Background(), 10)
		if err != nil {
			t.Fatalf("read controller decisions: %v", err)
		}
		return records
	}
}

// gateway is one running gateway process: the pinned LiteLLM with the
// alias-slice plugin and one alias that has two candidate deployments.
type gateway struct {
	url  string
	name string
	cmd  *exec.Cmd
}

// stop ends the gateway process. The record of the consumed decisions lives
// in the controller, so a stopped gateway forgets nothing that matters.
func (g *gateway) stop() {
	_ = exec.Command("docker", "stop", "-t", "2", g.name).Run()
	_ = g.cmd.Wait()
}

// startManagedProxy starts the pinned LiteLLM with the alias-slice plugin and
// one alias that has two candidate deployments.
func startManagedProxy(t *testing.T, controllerURL, providerURL string) *gateway {
	t.Helper()
	pluginDir, err := filepath.Abs(filepath.Join("..", "plugin"))
	if err != nil {
		t.Fatalf("resolve plugin dir: %v", err)
	}
	work := t.TempDir()
	configPath := filepath.Join(work, "config.json")
	proxyPort := freePort(t)
	cfg := map[string]any{
		"model_list": []map[string]any{
			{"model_name": hookAlias, "litellm_params": map[string]any{"model": hookOtherDeployment, "api_base": strings.TrimRight(providerURL, "/") + "/a/v1", "api_key": "sk-stub"}},
			{"model_name": hookAlias, "litellm_params": map[string]any{"model": hookChosenDeployment, "api_base": strings.TrimRight(providerURL, "/") + "/b/v1", "api_key": "sk-stub"}},
		},
		"router_settings":  map[string]any{"plugins": []string{"alias_slice_plugin.plugin"}, "num_retries": 0, "disable_cooldowns": true},
		"general_settings": map[string]any{},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("build LiteLLM config: %v", err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatalf("write LiteLLM config: %v", err)
	}
	name := fmt.Sprintf("hook-e2e-%d", time.Now().UnixNano())
	args := []string{"run", "--rm", "--name", name, "--network", "host",
		// The router carries no credential for a generic provider in this
		// proof, so the stand runs without a master key. The proof is about
		// the decision the gateway enforces, not about its authentication.
		"-e", "LITELLM_DANGEROUSLY_PERMIT_WEAK_OR_UNSET_MASTER_KEY=true",
		"-e", "ALIAS_GO_URL=" + controllerURL,
		"-e", "ALIAS_GO_TOKEN=" + hookControllerToken,
		"-e", "ALIAS_AUDIT_FILE=/tmp/hook-audit.jsonl",
		"-e", "ALIAS_READS_FILE=/tmp/hook-reads.jsonl",
		"-e", "ALIAS_CURRENT_FILE=/tmp/hook-current.json",
		// Every dispatch of the Codex Router path owns its decision, so the
		// gateway consumes the decision in the controller before it
		// dispatches, and the controller refuses a decision that another
		// request already consumed.
		"-e", "ALIAS_CONSUME_DECISION=1",
		"-v", configPath + ":/app/config.yaml:ro"}
	for _, file := range []string{"alias_slice_plugin.py", "alias_slice_policy.py"} {
		args = append(args, "-v", filepath.Join(pluginDir, file)+":/app/"+file+":ro")
	}
	args = append(args, image, "--config", "/app/config.yaml", "--port", fmt.Sprint(proxyPort))
	cmd := exec.Command("docker", args...)
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pinned LiteLLM: %v", err)
	}
	g := &gateway{name: name, cmd: cmd}
	t.Cleanup(g.stop)
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", proxyPort)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(proxyURL + "/health/liveliness")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				g.url = proxyURL
				return g
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	g.stop()
	t.Fatal("pinned LiteLLM did not become ready")
	return nil
}

// startHookRouter starts the real Codex Router with the public hook enabled
// and one generic provider that points at the gateway.
func startHookRouter(t *testing.T, src, controllerURL, gatewayURL string) int {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create router state dir: %v", err)
	}
	providers := map[string]any{
		"version": 1,
		"providers": []map[string]any{{
			"id":           "managed-gateway",
			"displayName":  "Managed Gateway",
			"baseUrl":      gatewayURL + "/v1",
			"adapter":      "openai-chat",
			"headers":      map[string]string{},
			"allowPrivate": true,
			"enabled":      true,
		}},
	}
	providersFile := filepath.Join(dir, "generic-providers.json")
	raw, err := json.MarshalIndent(providers, "", "  ")
	if err != nil {
		t.Fatalf("build generic providers: %v", err)
	}
	if err := os.WriteFile(providersFile, raw, 0o600); err != nil {
		t.Fatalf("write generic providers: %v", err)
	}
	hook := map[string]any{
		"version":            1,
		"controllerUrl":      controllerURL,
		"alias":              hookAlias,
		"managedProviders":   []string{"managed-gateway"},
		"unmanagedProviders": []string{},
		"tokenEnv":           "QUOTA_ROUTER_TOKEN",
		"timeoutMs":          5000,
	}
	hookRaw, err := json.MarshalIndent(hook, "", "  ")
	if err != nil {
		t.Fatalf("build hook config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "quota-router-hook.json"), hookRaw, 0o600); err != nil {
		t.Fatalf("write hook config: %v", err)
	}
	modelsFile := filepath.Join(dir, "user-models.json")
	writeHookUserModel(t, src, modelsFile)

	port := freePort(t)
	cmd := exec.Command("node", filepath.Join(src, "src", "api-forwarder.mjs"))
	cmd.Env = append(os.Environ(),
		"MODEL_ROUTER_TARGET=codex",
		"MODEL_ROUTER_QUIET=1",
		"MODEL_ROUTER_API_PORT="+fmt.Sprint(port),
		"MODEL_ROUTER_INTERNAL_KEY="+hookRouterKey,
		"MODEL_ROUTER_STATE_DIR="+stateDir,
		"MODEL_ROUTER_GENERIC_PROVIDERS="+providersFile,
		"MODEL_ROUTER_USER_MODELS="+modelsFile,
		"QUOTA_ROUTER_TOKEN="+hookControllerToken,
	)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the Codex Router forwarder: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
		if err == nil {
			request.Header.Set("Authorization", "Bearer "+hookRouterKey)
			response, err := http.DefaultClient.Do(request)
			if err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return port
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the Codex Router forwarder did not become ready")
	return 0
}

// writeHookUserModel asks the router for the model of the managed provider.
// The router owns the naming of a model, so the proof asks it.
func writeHookUserModel(t *testing.T, src, modelsFile string) {
	t.Helper()
	script := fmt.Sprintf("import { writeFileSync } from 'node:fs';\nimport { userModelEntry } from %q;\nconst entry = userModelEntry({ providerId: 'managed-gateway', upstreamId: %q, priority: 100 });\nwriteFileSync(process.env.MODEL_ROUTER_USER_MODELS, JSON.stringify({ version: 1, models: [entry] }, null, 2));\n",
		filepath.Join(src, "src", "user-models.mjs"), hookAlias)
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "MODEL_ROUTER_USER_MODELS="+modelsFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("write the user model catalogue: %v: %s", err, out)
	}
}

// hookGatewayModel asks the router for the gateway model id of the managed
// provider.
func hookGatewayModel(t *testing.T, src string) string {
	t.Helper()
	script := fmt.Sprintf("import { userModelEntry } from %q;\nprocess.stdout.write(userModelEntry({ providerId: 'managed-gateway', upstreamId: %q, priority: 100 }).gatewayModel);\n",
		filepath.Join(src, "src", "user-models.mjs"), hookAlias)
	out, err := exec.Command("node", "--input-type=module", "-e", script).Output()
	if err != nil {
		t.Fatalf("ask the router for the gateway model: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// routerChat sends one chat completion through the Codex Router.
func routerChat(t *testing.T, port int, session string) (int, string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"model":    hookGatewayModel(t, os.Getenv("CODEX_ROUTER_SRC")),
		"messages": []map[string]string{{"role": "user", "content": "ping"}},
	})
	if err != nil {
		t.Fatalf("build the router request: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port), strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("build the router request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+hookRouterKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("thread-id", session)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("call the router: %v", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read the router answer: %v", err)
	}
	return response.StatusCode, string(payload)
}

// assertGatewayFailure sends a request the gateway must refuse before it
// calls a provider.
func assertGatewayFailure(t *testing.T, proxyURL string, metadata map[string]any) {
	t.Helper()
	body := map[string]any{"model": hookAlias, "messages": []map[string]string{{"role": "user", "content": "ping"}}}
	if metadata != nil {
		body["metadata"] = metadata
	}
	raw, _ := json.Marshal(body)
	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("build the invalid gateway request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("call the invalid gateway request: %v", err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	if response.StatusCode < 500 {
		t.Fatalf("the gateway answer = %d, want a fail-closed 5xx: %s", response.StatusCode, payload)
	}
}

// gatewayChat sends one chat completion to the gateway and answers with the
// status and the body, so the test can tell a served request from a refused
// one.
func gatewayChat(t *testing.T, proxyURL string, metadata map[string]any) (int, string) {
	t.Helper()
	body := map[string]any{"model": hookAlias, "messages": []map[string]string{{"role": "user", "content": "ping"}}}
	if metadata != nil {
		body["metadata"] = metadata
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("build the gateway request: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("build the gateway request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("call the gateway: %v", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read the gateway answer: %v", err)
	}
	return response.StatusCode, string(payload)
}

// seedDecision stores one decision the controller would have made, so the
// gateway can be offered the same decision twice.
func seedDecision(t *testing.T, s *store.Store, decisionID, sessionID string, createdAt ...time.Time) {
	t.Helper()
	created := time.Now().UTC()
	if len(createdAt) > 0 {
		created = createdAt[0]
	}
	rec := store.RoutingDecisionRecord{
		DecisionID:         decisionID,
		PolicyVersion:      "routing.v1",
		SessionID:          sessionID,
		SelectedAlias:      hookAlias,
		SelectedProvider:   "openai",
		SelectedDeployment: hookChosenDeployment,
		Payload:            "{}",
		CreatedAt:          created,
	}
	if err := s.SaveRoutingDecision(context.Background(), rec); err != nil {
		t.Fatalf("seed the controller decision: %v", err)
	}
}

// assertConsumptions checks how many decisions the controller consumed. The
// record lives in the controller database, so it is the same for every
// gateway process.
func assertConsumptions(t *testing.T, s *store.Store, want int64, what string) {
	t.Helper()
	count, err := s.RoutingDecisionConsumptionCount(context.Background())
	if err != nil {
		t.Fatalf("read the consumptions: %v", err)
	}
	if count != want {
		t.Fatalf("the consumptions after %s = %d, want %d", what, count, want)
	}
}
