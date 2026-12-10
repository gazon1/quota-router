//go:build e2e

// One focused pinned-LiteLLM E2E for the request-scoped alias handoff:
// the real Go agent routes two sessions, the pinned LiteLLM plugin reads the
// metadata, the controller returns the exact decision, and only the chosen
// upstream deployment is called.
package alias_e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

const (
	image     = "ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
	masterKey = "sk-alias-e2e-master"
	token     = "alias-e2e-controller-token"
)

type stub struct {
	mu    sync.Mutex
	lanes map[string]int
}

func (s *stub) handler(w http.ResponseWriter, r *http.Request) {
	lane := ""
	for _, candidate := range []string{"a", "b"} {
		if strings.HasPrefix(r.URL.Path, "/"+candidate+"/") {
			lane = candidate
		}
	}
	if lane == "" || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.NotFound(w, r)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	s.lanes[lane]++
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-alias-e2e","object":"chat.completion","created":1700000000,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"pong-%s"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, lane)
}

func (s *stub) count(lane string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lanes[lane]
}

func (s *stub) snapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for lane, count := range s.lanes {
		out[lane] = count
	}
	return out
}

func TestRequestScopedHandoffOnPinnedLiteLLM(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required: %v", err)
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Fatalf("pinned LiteLLM image is required: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	provider := &stub{lanes: map[string]int{}}
	providerServer := httptest.NewServer(http.HandlerFunc(provider.handler))
	defer providerServer.Close()

	controllerURL, stopController := startController(t)
	proxyURL, stopProxy := startProxy(t, controllerURL, providerServer.URL)
	defer stopProxy()

	client := &agent.Client{
		ControllerURL: controllerURL,
		ProxyURL:      proxyURL,
		Token:         settings.Secret(token),
		ProxyKey:      settings.Secret(masterKey),
		HTTP:          &http.Client{Timeout: 30 * time.Second},
	}

	routedA := route(t, ctx, client, "session-a", "alias-a")
	routedB := route(t, ctx, client, "session-b", "alias-b")
	if routedA.Alias != "alias-a" || routedB.Alias != "alias-b" {
		t.Fatalf("routes = %q/%q, want alias-a/alias-b", routedA.Alias, routedB.Alias)
	}

	assertProxyCall(t, ctx, client, routedA, "a")
	assertProxyCall(t, ctx, client, routedB, "b")

	calls := provider.snapshot()
	if calls["a"] != 1 || calls["b"] != 1 {
		t.Fatalf("upstream calls after valid requests = %+v, want a=1 b=1", calls)
	}

	// Both sessions hit the proxy at the same time. The plugin must resolve
	// each request independently; no ordering may send A to B or B to A.
	const concurrent = 4
	start := make(chan struct{})
	errs := make(chan error, concurrent*2)
	var wg sync.WaitGroup
	for i := 0; i < concurrent; i++ {
		for _, routed := range []agent.Routed{routedA, routedB} {
			wg.Add(1)
			go func(routed agent.Routed) {
				defer wg.Done()
				<-start
				errs <- proxyCall(ctx, client, routed, strings.TrimPrefix(routed.Alias, "alias-"))
			}(routed)
		}
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent proxy request: %v", err)
		}
	}
	calls = provider.snapshot()
	if calls["a"] != 1+concurrent || calls["b"] != 1+concurrent {
		t.Fatalf("upstream calls after concurrent requests = %+v, want a=%d b=%d", calls, 1+concurrent, 1+concurrent)
	}

	// A request without metadata must fail closed: the plugin has no decision
	// to fetch and calls no upstream.
	assertProxyFailure(t, ctx, proxyURL, "alias-a", nil)
	assertNoNewCalls(t, provider, calls, "missing metadata")

	// An id that names no stored decision fails closed too.
	assertProxyFailure(t, ctx, proxyURL, "alias-a", map[string]any{
		"decision_id": "dec-unknown",
		"session_id":  "session-a",
	})
	assertNoNewCalls(t, provider, calls, "unknown decision")

	// A decision id from session A cannot be used with session B.
	assertProxyFailure(t, ctx, proxyURL, "alias-b", map[string]any{
		"decision_id": routedA.DecisionID,
		"session_id":  "session-b",
	})
	assertNoNewCalls(t, provider, calls, "cross-session decision")

	// A decision for alias-a cannot authorize alias-b even though the ids are
	// valid: the chosen deployment is not in alias-b's candidate set.
	assertProxyFailure(t, ctx, proxyURL, "alias-b", map[string]any{
		"decision_id": routedA.DecisionID,
		"session_id":  "session-a",
	})
	assertNoNewCalls(t, provider, calls, "wrong alias")

	// A controller failure also fails closed: the plugin cannot fall back to
	// any state it saw earlier.
	stopController()
	assertProxyFailure(t, ctx, proxyURL, "alias-a", map[string]any{
		"decision_id": routedA.DecisionID,
		"session_id":  "session-a",
	})
	assertNoNewCalls(t, provider, calls, "controller unavailable")

}

func startController(t *testing.T) (string, func()) {
	t.Helper()
	s, _ := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "alias-e2e.db"), BusyTimeout: 5 * time.Second}, slog.Default())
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
	cfg.Polling.Interval = 10 * time.Second
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"alias-a": {Model: "openai/slice-upstream-a", Deployment: "openai/slice-upstream-a", Enabled: &on},
		"alias-b": {Model: "openai/slice-upstream-b", Deployment: "openai/slice-upstream-b", Enabled: &on},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"openai": {Priority: 1, Models: map[string]int{"alias-a": 1, "alias-b": 2}},
	}
	opts := server.Options{Config: cfg, AuthToken: token, Store: s, Usage: s}
	srv := server.New(nil, opts)
	t.Cleanup(srv.Close)
	httpServer := httptest.NewServer(srv.Handler())
	var once sync.Once
	stop := func() { once.Do(httpServer.Close) }
	t.Cleanup(stop)
	return httpServer.URL, stop
}

func route(t *testing.T, ctx context.Context, client *agent.Client, session, alias string) agent.Routed {
	t.Helper()
	routed, err := client.Route(ctx, routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    session,
		Capabilities: &routing.RequiredCapabilities{},
		Override:     &routing.ManualOverride{ModelAlias: alias},
	})
	if err != nil {
		t.Fatalf("route %s/%s: %v", session, alias, err)
	}
	if routed.DecisionID == "" || routed.SessionID != session {
		t.Fatalf("route %s/%s returned ids %q/%q", session, alias, routed.DecisionID, routed.SessionID)
	}
	return routed
}

func assertProxyCall(t *testing.T, ctx context.Context, client *agent.Client, routed agent.Routed, lane string) {
	t.Helper()
	if err := proxyCall(ctx, client, routed, lane); err != nil {
		t.Fatalf("pinned LiteLLM alias %s: %v", routed.Alias, err)
	}
}

func proxyCall(ctx context.Context, client *agent.Client, routed agent.Routed, lane string) error {
	req, err := client.ProxyRequest(ctx, routed, []byte(`{"model":"ignored","messages":[{"role":"user","content":"ping"}]}`))
	if err != nil {
		return fmt.Errorf("build proxy request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("call pinned LiteLLM: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pinned LiteLLM alias %s = %d: %s", routed.Alias, resp.StatusCode, body)
	}
	want := "pong-" + lane
	if !bytes.Contains(body, []byte(want)) {
		return fmt.Errorf("pinned LiteLLM alias %s reached the wrong upstream: got %s, want %q", routed.Alias, body, want)
	}
	return nil
}

func assertProxyFailure(t *testing.T, ctx context.Context, proxyURL, model string, metadata map[string]any) {
	t.Helper()
	body := map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "ping"}}}
	if metadata != nil {
		body["metadata"] = metadata
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build invalid proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+masterKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("call invalid request: %v", err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 500 {
		t.Fatalf("invalid request status = %d, want fail-closed 5xx: %s", resp.StatusCode, payload)
	}
}

func assertNoNewCalls(t *testing.T, provider *stub, before map[string]int, label string) {
	t.Helper()
	after := provider.snapshot()
	if after["a"] != before["a"] || after["b"] != before["b"] {
		t.Fatalf("%s reached an upstream: before=%+v after=%+v", label, before, after)
	}
}

func startProxy(t *testing.T, controllerURL, providerURL string) (string, func()) {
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
			{"model_name": "alias-a", "litellm_params": map[string]any{"model": "openai/slice-upstream-a", "api_base": strings.TrimRight(providerURL, "/") + "/a/v1", "api_key": "sk-stub"}},
			{"model_name": "alias-b", "litellm_params": map[string]any{"model": "openai/slice-upstream-b", "api_base": strings.TrimRight(providerURL, "/") + "/b/v1", "api_key": "sk-stub"}},
		},
		"router_settings":  map[string]any{"plugins": []string{"alias_slice_plugin.plugin"}, "num_retries": 0, "disable_cooldowns": true},
		"general_settings": map[string]any{"master_key": "os.environ/LITELLM_MASTER_KEY"},
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatalf("write LiteLLM config: %v", err)
	}
	name := fmt.Sprintf("alias-e2e-%d", time.Now().UnixNano())
	args := []string{"run", "--rm", "--name", name, "--network", "host",
		"-e", "LITELLM_MASTER_KEY=" + masterKey,
		"-e", "ALIAS_GO_URL=" + controllerURL,
		"-e", "ALIAS_GO_TOKEN=" + token,
		"-e", "ALIAS_AUDIT_FILE=/tmp/alias-audit.jsonl",
		"-e", "ALIAS_READS_FILE=/tmp/alias-reads.jsonl",
		"-e", "ALIAS_CURRENT_FILE=/tmp/alias-current.json",
		"-v", configPath + ":/app/config.yaml:ro"}
	for _, name := range []string{"alias_slice_plugin.py", "alias_slice_policy.py"} {
		args = append(args, "-v", filepath.Join(pluginDir, name)+":/app/"+name+":ro")
	}
	args = append(args, image, "--config", "/app/config.yaml", "--port", fmt.Sprint(proxyPort))
	cmd := exec.Command("docker", args...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pinned LiteLLM: %v", err)
	}
	stop := func() {
		_ = exec.Command("docker", "stop", "-t", "2", name).Run()
		_ = cmd.Wait()
	}
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", proxyPort)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(proxyURL + "/health/liveliness")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return proxyURL, stop
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	stop()
	t.Fatal("pinned LiteLLM did not become ready")
	return "", nil
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}
