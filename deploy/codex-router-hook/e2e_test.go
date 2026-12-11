// Package codexrouterhook holds the dynamic end-to-end proof of the Codex
// Router per-dispatch decision hook.
//
// The proof runs three real pieces against each other: the Codex Router
// revision that carries the public hook, the Go controller that owns the
// route decision, and an upstream that plays the gateway's role: it reads the
// decision the request carries and refuses a request whose decision names
// another deployment.
//
// The router revision is a checkout, not a patch: the hook is a public
// extension point of the router, so the proof must run against a router that
// carries it. CODEX_ROUTER_SRC names that checkout.
package codexrouterhook

import (
	"context"
	"crypto/rand"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// The decision identity travels in two headers. The router refuses to forward
// outbound headers whose names look like a credential, and the session
// identity is the conversation of the request.
const (
	decisionHeader   = "x-quota-decision-id"
	conversationHead = "x-quota-conversation-id"
)

const (
	controllerToken = "codex-router-hook-controller-token"
	routerKey       = "codex-router-hook-internal-key-with-sufficient-length"
	managedAlias    = "managed"
	deployment      = "openai/glyph:free"
)

func TestCodexRouterHookObtainsOneDecisionPerDispatch(t *testing.T) {
	src := os.Getenv("CODEX_ROUTER_SRC")
	if src == "" {
		t.Skip("CODEX_ROUTER_SRC is not set: the Codex Router revision that carries the hook is not checked out")
	}
	if _, err := os.Stat(filepath.Join(src, "src", "api-forwarder.mjs")); err != nil {
		t.Fatalf("CODEX_ROUTER_SRC does not hold a Codex Router checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, "src", "quota-router-hook.mjs")); err != nil {
		t.Fatalf("the Codex Router revision does not carry the quota-router hook: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed: the Codex Router forwarder cannot run")
	}

	ctx := context.Background()
	controller := startController(t, ctx)
	upstream := startUpstream(t, controller)
	router := startRouter(t, src, controller.baseURL, upstream.baseURL)
	gatewayModel := writeUserModel(t, src)

	// One dispatch, one decision.
	sessionA := uuid()
	response := router.chat(t, gatewayModel, sessionA)
	require.Equal(t, http.StatusOK, response.status, response.body)
	require.Len(t, upstream.requests(), 1)
	first := upstream.requests()[0]
	assert.Equal(t, sessionA, first.conversation, "the upstream request must carry the session of its own dispatch")
	assert.NotEmpty(t, first.id)
	assert.Equal(t, deployment, first.deployment, "the gateway must enforce the deployment the controller chose")
	assert.Equal(t, first.id, first.metadataID, "the body metadata must name the decision of the dispatch")
	assert.Equal(t, sessionA, first.metadataConv, "the body metadata must name the session of the dispatch")

	decisions := controller.decisions(t)
	require.Len(t, decisions, 1, "one dispatch must produce exactly one controller decision")
	assert.Equal(t, first.id, decisions[0].DecisionID)
	assert.Equal(t, sessionA, decisions[0].SessionID)
	assert.Equal(t, deployment, decisions[0].SelectedDeployment)

	// A second turn of the same session and a turn of another session keep
	// their own decisions: a decision belongs to a dispatch, not to a session.
	second := router.chat(t, gatewayModel, sessionA)
	require.Equal(t, http.StatusOK, second.status, second.body)
	sessionB := uuid()
	third := router.chat(t, gatewayModel, sessionB)
	require.Equal(t, http.StatusOK, third.status, third.body)

	// Two concurrent dispatches of two sessions at the same time, and two
	// concurrent turns of one session at the same time.
	// Two sessions dispatch at the same time, and one session sends two turns
	// at the same time.
	shared := uuid()
	concurrent := []string{uuid(), uuid(), shared, shared}
	responses := make([]chatResponse, len(concurrent))
	var wg sync.WaitGroup
	for i := range concurrent {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			responses[i] = router.chat(t, gatewayModel, concurrent[i])
		}(i)
	}
	wg.Wait()
	for i := range responses {
		require.Equal(t, http.StatusOK, responses[i].status, responses[i].body)
	}

	// Every dispatch produced exactly one decision and reached the upstream
	// exactly once.
	requests := upstream.requests()
	require.Len(t, requests, 7, "every dispatch must reach the upstream exactly once")
	decisions = controller.decisions(t)
	require.Len(t, decisions, 7, "every dispatch must produce its own controller decision")

	// The decision identity belongs to the dispatch: no id is reused, and
	// every id belongs to the session of its own dispatch. The mapping is
	// checked by id, not by the order the requests arrived in.
	byID := map[string]string{}
	for _, request := range requests {
		require.NotEmpty(t, request.id, "every dispatch must carry a decision identity")
		assert.NotContains(t, byID, request.id, "two dispatches must not share a decision")
		assert.Equal(t, request.id, request.metadataID, "the body metadata must name the decision of its own dispatch")
		assert.Equal(t, request.conversation, request.metadataConv, "the body metadata must name the session of its own dispatch")
		byID[request.id] = request.conversation
	}
	for _, decision := range decisions {
		session, ok := byID[decision.DecisionID]
		require.True(t, ok, "the controller decision %q must be the decision of a dispatch", decision.DecisionID)
		assert.Equal(t, session, decision.SessionID, "a decision must belong to the session of its own dispatch")
	}
	// The first dispatch keeps its own decision: no later dispatch reuses it.
	assert.Len(t, byID, 7)
	// Two turns of one session own two decisions, the concurrent sessions own
	// one each, and the two concurrent turns of one session own two.
	perSession := map[string]int{}
	for _, decision := range decisions {
		perSession[decision.SessionID]++
	}
	assert.Equal(t, 2, perSession[sessionA], "two turns of one session own two decisions")
	assert.Equal(t, 1, perSession[sessionB])
	// The two concurrent turns of one session own two decisions of their own.
	assert.Equal(t, 2, perSession[shared], "two concurrent turns of one session own two decisions")
	for _, session := range concurrent[:2] {
		assert.Equal(t, 1, perSession[session])
	}

	// A controller that cannot choose a route stops the dispatch: the upstream
	// is never called without a decision.
	writeHookConfig(t, router.stateDir, controller.baseURL, "no-route")
	before := len(upstream.requests())
	refused := router.chat(t, gatewayModel, uuid())
	assert.Equal(t, http.StatusServiceUnavailable, refused.status, refused.body)
	assert.Len(t, upstream.requests(), before, "a refused decision must not reach the upstream")

	writeReport(t, report{
		Issue:       "gazon1/quota-router#179",
		UpstreamPR:  "duolahypercho/codex-router#1230",
		Router:      routerRevision(src),
		Decisions:   len(decisions),
		Dispatches:  len(upstream.requests()),
		RefusedCode: refused.status,
		Upstream:    len(upstream.requests()) - before,
	})
}

// controller is the real Go controller behind its HTTP API.
type controller struct {
	baseURL string
	store   *store.Store
	server  *httptest.Server
}

func startController(t *testing.T, ctx context.Context) *controller {
	t.Helper()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(store.Config{Path: filepath.Join(dir, "controller.db")}, log)
	require.NoError(t, err)
	require.NoError(t, st.Migrate(ctx))

	cfg := config.Default()
	on := true
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		managedAlias: {
			Model:        "commandcode/glyph:free",
			Deployment:   deployment,
			Enabled:      &on,
			Capabilities: config.Capabilities{Streaming: config.CapabilitySupported, ToolCalling: config.CapabilitySupported},
		},
		// An alias whose provider has no quota at all can never be selected,
		// so the controller refuses the route request instead of choosing it.
		"no-route": {Model: "empty-provider/glyph:free", Deployment: deployment, Enabled: &on},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode":    {Priority: 1, Models: map[string]int{managedAlias: 1}},
		"empty-provider": {Priority: 2, Models: map[string]int{"no-route": 1}},
	}
	cfg.Routing.Mode = settings.RoutingModeActive

	now := time.Now().UTC()
	limit, used := 100.0, 20.0
	require.NoError(t, st.SavePollResult(ctx, store.PollResult{
		Provider: "commandcode",
		Snapshot: store.QuotaSnapshot{
			Provider:   "commandcode",
			State:      store.QuotaAvailable,
			Source:     "e2e",
			Confidence: store.Reported,
			ObservedAt: now,
			Windows: []store.QuotaWindow{{
				Window: "5h", Limit: &limit, Used: &used, Remaining: &used, ResetAt: ptr(now.Add(time.Hour)),
			}},
		},
		Health:      store.HealthRecord{Provider: "commandcode", State: store.Healthy, ObservedAt: now},
		AttemptedAt: now,
	}))

	srv := server.New(log, server.Options{Config: cfg, AuthToken: controllerToken, Store: st})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = st.Close()
	})
	return &controller{baseURL: ts.URL, store: st, server: ts}
}

func (c *controller) decisions(t *testing.T) []store.RoutingDecisionRecord {
	t.Helper()
	records, err := c.store.LatestRoutingDecisions(context.Background(), 10)
	require.NoError(t, err)
	return records
}

// upstream is the stub gateway: it reads the decision the request carries,
// refuses a request whose decision does not name the chosen deployment, and
// records what it saw.
type upstream struct {
	baseURL string
	mu      sync.Mutex
	seen    []upstreamRequest
}

type upstreamRequest struct {
	id           string
	conversation string
	deployment   string
	metadataID   string
	metadataConv string
}

func startUpstream(t *testing.T, c *controller) *upstream {
	t.Helper()
	u := &upstream{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decisionID := r.Header.Get(decisionHeader)
		conversation := r.Header.Get(conversationHead)
		// The gateway reads the decision identity from the body metadata, so
		// the transport proof records it there as well.
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var carried struct {
			Metadata struct {
				DecisionID string `json:"decision_id"`
				SessionID  string `json:"session_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &carried); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// A request without a decision identity, or with one that names another
		// dispatch, never reaches a provider: the gateway refuses it first.
		if decisionID == "" || conversation == "" ||
			carried.Metadata.DecisionID == "" || carried.Metadata.SessionID == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if carried.Metadata.DecisionID != decisionID || carried.Metadata.SessionID != conversation {
			w.WriteHeader(http.StatusConflict)
			return
		}
		chosen := ""
		// The gateway resolves the deployment from the decision the request
		// carries, exactly like the alias-slice plugin does.
		request, err := http.NewRequestWithContext(r.Context(), http.MethodGet,
			fmt.Sprintf("%s/v1/alias/decisions/%s?session_id=%s", c.baseURL, decisionID, conversation), nil)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		request.Header.Set("Authorization", "Bearer "+controllerToken)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			w.WriteHeader(http.StatusConflict)
			return
		}
		var document struct {
			ChosenDeployment string `json:"chosen_deployment"`
		}
		if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		chosen = document.ChosenDeployment
		if chosen != deployment {
			w.WriteHeader(http.StatusConflict)
			return
		}
		u.mu.Lock()
		u.seen = append(u.seen, upstreamRequest{
			id:           decisionID,
			conversation: conversation,
			deployment:   chosen,
			metadataID:   carried.Metadata.DecisionID,
			metadataConv: carried.Metadata.SessionID,
		})
		u.mu.Unlock()
		body, _ := json.Marshal(map[string]any{
			"id":      "chatcmpl-codex-router-hook",
			"object":  "chat.completion",
			"model":   "commandcode/glyph:free",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)
	u.baseURL = ts.URL
	return u
}

func (u *upstream) requests() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamRequest{}, u.seen...)
}

// router is the real Codex Router forwarder with the public hook enabled.
type router struct {
	port     int
	stateDir string
}

func startRouter(t *testing.T, src, controllerURL, upstreamURL string) *router {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	providersFile := filepath.Join(dir, "generic-providers.json")
	providers := fmt.Sprintf(`{
  "version": 1,
  "providers": [
    {
      "id": "managed-gateway",
      "displayName": "Managed Gateway",
      "baseUrl": "%s/v1",
      "adapter": "openai-chat",
      "headers": {},
      "allowPrivate": true,
      "enabled": true
    }
  ]
}
`, upstreamURL)
	require.NoError(t, os.WriteFile(providersFile, []byte(providers), 0o600))
	modelsFile := filepath.Join(dir, "user-models.json")
	writeUserModelFile(t, src, modelsFile)
	writeHookConfig(t, stateDir, controllerURL, managedAlias)

	port := freePort(t)
	cmd := exec.Command("node", filepath.Join(src, "src", "api-forwarder.mjs"))
	cmd.Env = append(os.Environ(),
		"MODEL_ROUTER_TARGET=codex",
		"MODEL_ROUTER_QUIET=1",
		"MODEL_ROUTER_API_PORT="+fmt.Sprint(port),
		"MODEL_ROUTER_INTERNAL_KEY="+routerKey,
		"MODEL_ROUTER_STATE_DIR="+stateDir,
		"MODEL_ROUTER_GENERIC_PROVIDERS="+providersFile,
		"MODEL_ROUTER_USER_MODELS="+modelsFile,
		"QUOTA_ROUTER_TOKEN="+controllerToken,
	)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	r := &router{port: port, stateDir: stateDir}
	r.waitReady(t)
	return r
}

// waitReady waits for the forwarder to serve its health endpoint.
func (r *router) waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", r.port), nil)
		if err == nil {
			request.Header.Set("Authorization", "Bearer "+routerKey)
			response, err := http.DefaultClient.Do(request)
			if err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the Codex Router forwarder did not become ready on port %d", r.port)
}

// writeUserModel asks the router for the curated model of the managed
// provider and writes the catalogue the forwarder reads. The router owns the
// naming of a model, so the proof asks it instead of guessing the id.
func writeUserModelFile(t *testing.T, src, modelsFile string) {
	t.Helper()
	script := fmt.Sprintf(`
import { writeFileSync } from "node:fs";
import { userModelEntry } from %q;
const entry = userModelEntry({ providerId: "managed-gateway", upstreamId: "managed-model", priority: 100 });
writeFileSync(process.env.MODEL_ROUTER_USER_MODELS, JSON.stringify({ version: 1, models: [entry] }, null, 2));
`, filepath.Join(src, "src", "user-models.mjs"))
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "MODEL_ROUTER_USER_MODELS="+modelsFile)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// gatewayModel asks the router for the gateway model id of the managed
// provider. The router owns the naming of a model, so the proof asks it
// instead of guessing the id.
func writeUserModel(t *testing.T, src string) string {
	t.Helper()
	script := fmt.Sprintf(`
import { userModelEntry } from %q;
process.stdout.write(userModelEntry({ providerId: "managed-gateway", upstreamId: "managed-model", priority: 100 }).gatewayModel);
`, filepath.Join(src, "src", "user-models.mjs"))
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

type chatResponse struct {
	status int
	body   string
}

func (r *router) chat(t *testing.T, model, session string) chatResponse {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, model)
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", r.port), strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+routerKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("thread-id", session)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return chatResponse{status: response.StatusCode, body: string(payload)}
}

// writeHookConfig writes the public hook configuration of the router.
func writeHookConfig(t *testing.T, stateDir, controllerURL, alias string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	document := map[string]any{
		"version":            1,
		"controllerUrl":      controllerURL,
		"alias":              alias,
		"managedProviders":   []string{"managed-gateway"},
		"unmanagedProviders": []string{},
		"tokenEnv":           "QUOTA_ROUTER_TOKEN",
		"timeoutMs":          5000,
	}
	raw, err := json.MarshalIndent(document, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "quota-router-hook.json"), raw, 0o600))
}

// report is the evidence of one run of the proof.
type report struct {
	Issue       string `json:"issue"`
	UpstreamPR  string `json:"upstream_pull_request"`
	Router      string `json:"codex_router_revision"`
	Decisions   int    `json:"controller_decisions"`
	Dispatches  int    `json:"upstream_dispatches"`
	RefusedCode int    `json:"refused_dispatch_status"`
	Upstream    int    `json:"upstream_requests_after_the_refusal"`
}

// writeReport writes the evidence of the run when the caller asks for it.
func writeReport(t *testing.T, value report) {
	t.Helper()
	path := os.Getenv("QUOTA_ROUTER_HOOK_REPORT")
	if path == "" {
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoRoot(t), path)
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, append(raw, byte('\n')), 0o644))
}

// repoRoot names the root of the repository, so that a relative report path
// means the same thing from any package directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("the repository root was not found")
		}
		dir = parent
	}
}

// routerRevision names the router revision the proof ran against.
func routerRevision(src string) string {
	out, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output()
	if err != nil {
		return src
	}
	return strings.TrimSpace(string(out))
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func uuid() string {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		panic(err)
	}
	buffer[6] = (buffer[6] & 0x0f) | 0x40
	buffer[8] = (buffer[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buffer[0:4], buffer[4:6], buffer[6:8], buffer[8:10], buffer[10:16])
}

func ptr[T any](value T) *T {
	return &value
}
