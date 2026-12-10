package agent_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentContract is the #20 contract test: route, call the proxy directly
// with the returned alias, report the attempt, and prove the controller outage
// behaviour. It runs against a real controller (server + SQLite), not a stub, so
// the documented contract is what is exercised.
func TestAgentContract(t *testing.T) {
	h := newHarness(t)
	h.seed(t, "commandcode", store.QuotaAvailable, 80)
	h.seed(t, "minimax", store.QuotaAvailable, 80)

	ctx := context.Background()
	got, err := h.client.Route(ctx, routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{ToolCalling: true},
		TaskClass:    routing.TaskCoding,
	})
	require.NoError(t, err, "Route")
	assert.Equal(t, "cc-coding", got.Alias)
	assert.Equal(t, "commandcode", got.Provider)
	assert.NotEmpty(t, got.DecisionID, "correlation ids missing")
	assert.NotEmpty(t, got.RequestID, "correlation ids missing")
	assert.Equal(t, "session-1", got.SessionID, "session id missing from the routed decision")
	// The controller persisted that exact decision, so the ids join up.
	assert.Equal(t, got.DecisionID, h.decisionID(t), "persisted decision id")

	const prompt = "the-secret-prompt-marker"
	reply, err := h.client.Chat(ctx, got, []byte(`{"model":"ignored-by-agent","messages":[{"role":"user","content":"`+prompt+`"}]}`))
	require.NoError(t, err, "Chat")
	assert.Equal(t, http.StatusOK, reply.Status)
	assert.Equal(t, agent.OutcomeSuccess, reply.Outcome)
	// The proxy saw the routed alias and the same correlation id, and the
	// controller never saw the prompt.
	call := h.proxy.last()
	assert.Equal(t, "cc-coding", call.model, "want the routed alias cc-coding")
	assert.Equal(t, got.DecisionID, call.metadata["decision_id"], "the proxy request does not name the decision")
	assert.Equal(t, "session-1", call.metadata["session_id"], "the proxy request does not name the session")
	// This asserts what ProxyRequest sets, not that LiteLLM honours the header:
	// on the pinned image it neither echoes nor forwards X-Request-Id, which is
	// why correlation relies on request_id/attempt rather than this header.
	assert.Equal(t, got.RequestID, call.requestID)
	for _, body := range h.controllerBodies() {
		assert.NotContains(t, body, prompt, "the controller received prompt content")
	}

	require.NoError(t, h.client.Report(ctx, got, reply.Attempt(1)), "Report")
	row := h.usageRow(t)
	assert.Equal(t, got.RequestID, row.RequestID, "usage row correlation")
	assert.Equal(t, got.DecisionID, row.DecisionID, "usage row correlation")
	assert.Equal(t, "commandcode", row.Provider, "usage row route")
	assert.Equal(t, "cc-coding", row.Model, "usage row route")
	require.NotNil(t, row.InputTokens)
	assert.Equal(t, 1200, *row.InputTokens, "want the reported 1200/34")
	require.NotNil(t, row.OutputTokens)
	assert.Equal(t, 34, *row.OutputTokens, "want the reported 1200/34")
	assert.Equal(t, store.OutcomeSuccess, row.Outcome, "usage row provenance")
	assert.Equal(t, store.StreamNotStreamed, row.StreamState, "usage row stream state")
	assert.Equal(t, store.TokenProxyReported, row.InputProvenance, "usage row provenance")
	assert.Equal(t, agent.Source, row.Source, "usage row provenance")

	// A repeated report writes nothing and still succeeds (idempotent).
	require.NoError(t, h.client.Report(ctx, got, reply.Attempt(1)), "repeated Report")
	assert.Equal(t, 1, h.usageCount(t), "usage rows after a repeated report")
}

// TestAgentNoRouteIsNotAnOutage proves a policy answer is not turned into a
// manual route: 409 means no eligible model, which a fallback would overrule.
func TestAgentNoRouteIsNotAnOutage(t *testing.T) {
	h := newHarness(t)
	h.client.Manual = agent.ManualRoute{Alias: "mm-fast", Provider: "minimax"}
	h.seed(t, "commandcode", store.QuotaExhausted, 0)
	h.seed(t, "minimax", store.QuotaExhausted, 0)

	_, err := h.client.Route(context.Background(), routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, agent.ErrNoRoute.Error())
}

// A controller in manual mode answers a request without an explicit route
// with the no-route result. That is a policy answer, so the agent must not
// replace it with its local manual route: the fallback belongs to a controller
// outage, not to a refusal.
func TestAgentManualModeIsNotAnOutage(t *testing.T) {
	h := newHarnessInMode(t, settings.RoutingModeManual)
	h.client.Manual = agent.ManualRoute{Alias: "mm-fast", Provider: "minimax"}
	h.seed(t, "commandcode", store.QuotaAvailable, 80)
	h.seed(t, "minimax", store.QuotaAvailable, 80)

	_, err := h.client.Route(context.Background(), routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, agent.ErrNoRoute.Error())
	assert.ErrorContains(t, err, "explicit route is required", "the agent lost the reason of the refusal")
}

// TestAgentReportsRouteTelemetry is the reporting-boundary half of the event
// contract: the agent reports what it knows about the attempt, and what it
// does not know stays absent.
func TestAgentReportsRouteTelemetry(t *testing.T) {
	h := newHarness(t)
	h.seed(t, "commandcode", store.QuotaAvailable, 80)
	h.seed(t, "minimax", store.QuotaAvailable, 80)

	ctx := context.Background()
	got, err := h.client.Route(ctx, routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskCoding,
	})
	require.NoError(t, err, "Route")
	reply, err := h.client.Chat(ctx, got, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	require.NoError(t, err, "Chat")
	require.NoError(t, h.client.Report(ctx, got, reply.Attempt(1)), "Report")
	row := h.usageRow(t)
	assert.Equal(t, string(routing.TaskCoding), row.TaskClass, "task class")
	assert.Equal(t, store.RouteController, row.RouteSource, "route source")
	require.NotNil(t, row.LatencyMS, "latency = %v, want the measured duration", row.LatencyMS)
	assert.GreaterOrEqual(t, *row.LatencyMS, int64(0), "latency")
}

// TestAgentManualRouteIsReportedAsManual: the manual fallback is a route of
// its own, and the event says so instead of pretending the controller chose
// it.
func TestAgentManualRouteIsReportedAsManual(t *testing.T) {
	h := newHarness(t)
	h.client.Manual = agent.ManualRoute{Alias: "cc-coding", Provider: "commandcode"}

	down := *h.client
	down.ControllerURL = "http://127.0.0.1:1"
	got, err := down.Route(context.Background(), routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	})
	require.NoError(t, err, "manual Route")
	require.NoError(t, h.client.Report(context.Background(), got, agent.Attempt{Number: 1, Outcome: agent.OutcomeSuccess}), "Report")
	row := h.usageRow(t)
	assert.Equal(t, store.RouteManual, row.RouteSource, "route source")
}

// TestAgentReportFailureDoesNotChangeTheRequest is the non-invasion rule:
// telemetry is best effort. A controller that cannot store the report must not
// change the answer the caller already got.
func TestAgentReportFailureDoesNotChangeTheRequest(t *testing.T) {
	h := newHarness(t)

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	c := *h.client
	c.ControllerURL = failing.URL

	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-1"}
	reply, err := c.Chat(context.Background(), routed, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	require.NoError(t, err, "Chat")
	assert.Equal(t, http.StatusOK, reply.Status, "reply = %d %q, want the proxy answer unchanged", reply.Status, reply.Body)
	assert.NotEmpty(t, reply.Body, "reply body")
	require.Error(t, c.Report(context.Background(), routed, reply.Attempt(1)), "a failing usage report was reported as a success")
}

// TestAgentControllerDownFailsClosedAndManual is the documented outage rule:
// with no manual route the call fails closed; with one it proceeds visibly and
// reports usage with no decision id.
func TestAgentControllerDownFailsClosedAndManual(t *testing.T) {
	h := newHarness(t)
	h.seed(t, "commandcode", store.QuotaAvailable, 80)
	req := routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	}

	down := *h.client
	down.ControllerURL = "http://127.0.0.1:1" // nothing listens here
	_, err := down.Route(context.Background(), req)
	require.Error(t, err)
	assert.ErrorContains(t, err, agent.ErrControllerUnavailable.Error())

	down.Manual = agent.ManualRoute{Alias: "cc-coding", Provider: "commandcode"}
	got, err := down.Route(context.Background(), req)
	require.NoError(t, err, "manual Route")
	assert.True(t, got.Manual, "want a visible manual route with no decision id")
	assert.Equal(t, "cc-coding", got.Alias, "want a visible manual route with no decision id")
	assert.Equal(t, "", got.DecisionID, "want a visible manual route with no decision id")

	// A manual route still reports, and the row names no decision. A cancelled
	// attempt carries no counts: missing is not zero.
	require.NoError(t, h.client.Report(context.Background(), got, agent.Attempt{Number: 1, Outcome: agent.OutcomeCancelled}), "Report")
	row := h.usageRow(t)
	assert.Equal(t, "", row.DecisionID, "want no decision id and CANCELLED")
	assert.Equal(t, store.OutcomeCancelled, row.Outcome, "want no decision id and CANCELLED")
	assert.Nil(t, row.InputTokens, "cancelled attempt stored token counts")
	assert.Nil(t, row.OutputTokens, "cancelled attempt stored token counts")
}

// A transport failure is an attempt too: the usage history must learn that
// the call never reached the provider, and under which class, without the
// transport error itself being stored.
func TestAgentNamesTransportFailures(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode"}

	t.Run("connection refused", func(t *testing.T) {
		c := *h.client
		// Nothing listens there: the connection fails before the request is
		// written.
		c.ProxyURL = "http://127.0.0.1:1"
		_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
		require.Error(t, err, "the failed call was reported as a success")
		assert.Equal(t, agent.ErrorNetwork, attempt.ErrorClass, "a refused connection is a network failure")
		assert.Equal(t, agent.OutcomeFailedBeforeFirstToken, attempt.Outcome)
		assert.NotNil(t, attempt.LatencyMS, "the failed attempt carries no measurement")
	})

	t.Run("transport timeout", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * time.Second)
		}))
		defer slow.Close()
		c := *h.client
		c.ProxyURL = slow.URL
		c.HTTP = &http.Client{Timeout: 50 * time.Millisecond}
		_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
		require.Error(t, err, "the timed out call was reported as a success")
		assert.Equal(t, agent.ErrorTimeout, attempt.ErrorClass, "a transport timeout is a timeout")
	})

	t.Run("cancellation", func(t *testing.T) {
		c := *h.client
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, attempt, err := c.ChatAttempt(ctx, routed, []byte(`{"messages":[]}`))
		require.Error(t, err, "the cancelled call was reported as a success")
		assert.Equal(t, agent.OutcomeCancelled, attempt.Outcome, "the caller abandoned the attempt")
	})
}

// TestAgentRejectsInvalidRequest keeps validation at the contract boundary, so a
// malformed request never reaches the controller.
func TestAgentRejectsInvalidRequest(t *testing.T) {
	h := newHarness(t)
	_, err := h.client.Route(context.Background(), routing.RouteRequest{Version: 2, SessionID: "s", Capabilities: &routing.RequiredCapabilities{}})
	assert.Error(t, err, "version 2 was accepted")
	_, err = h.client.Route(context.Background(), routing.RouteRequest{Version: 1, SessionID: "s"})
	assert.Error(t, err, "a request without capabilities was accepted")
	assert.Empty(t, h.controllerBodies(), "an invalid request reached the controller")
}

// TestProxyRequestRejectsNonObjectBodies is a regression test: "null" unmarshals
// into a nil map with no error, so an unguarded write to it panicked the agent.
// Every case must return an ordinary error.
func TestProxyRequestRejectsNonObjectBodies(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode"}
	for _, body := range []string{"null", "[]", "", "{oops", `"str"`, "123", "   "} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("body %q panicked: %v", body, r)
				}
			}()
			_, err := h.client.ProxyRequest(context.Background(), routed, []byte(body))
			assert.Error(t, err, "body %q was accepted", body)
		}()
	}
	// The valid empty object still works: nothing about the fix may narrow it.
	req, err := h.client.ProxyRequest(context.Background(), routed, []byte(`{}`))
	require.NoError(t, err, "empty object rejected")
	assert.Empty(t, req.Header.Get("X-Request-Id"), "on an unrouted request")
}

// TestProxyRequestDeclaresThatTheAgentReportsTheAttempt keeps the proxy from
// adding a row of its own for an attempt the agent reports: the two rows
// would be one attempt on record twice (docs/request-usage.md).
func TestProxyRequestDeclaresThatTheAgentReportsTheAttempt(t *testing.T) {
	h := newHarness(t)
	h.client.SelfReportedSecret = settings.Secret("e2e-self-reported-secret")
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-1"}
	req, err := h.client.ProxyRequest(context.Background(), routed, []byte(`{}`))
	require.NoError(t, err, "the request was refused")
	assert.Equal(t, "e2e-self-reported-secret", req.Header.Get("X-Quota-Router-Self-Reported"),
		"the proxy is not told that this client reports the attempt itself")
}

func TestProxyRequestAddsTheRequestScopedHandoffMetadata(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{
		Alias: "cc-coding", Provider: "commandcode", SessionID: "session-1", DecisionID: "dec-1",
	}
	req, err := h.client.ProxyRequest(context.Background(), routed, []byte(`{"metadata":{"trace":"keep"}}`))
	require.NoError(t, err)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	var payload struct {
		Metadata map[string]string `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	assert.Equal(t, "keep", payload.Metadata["trace"])
	assert.Equal(t, "dec-1", payload.Metadata["decision_id"])
	assert.Equal(t, "session-1", payload.Metadata["session_id"])

	_, err = h.client.ProxyRequest(context.Background(), routed, []byte(`{"metadata":[]}`))
	assert.Error(t, err, "non-object metadata must not be silently replaced")
}

func TestProxyRequestRemovesHandoffKeysFromAManualRoute(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", Manual: true}
	req, err := h.client.ProxyRequest(context.Background(), routed, []byte(
		`{"metadata":{"trace":"keep","decision_id":"stale","session_id":"stale"}}`))
	require.NoError(t, err)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	var payload struct {
		Metadata map[string]string `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	assert.Equal(t, "keep", payload.Metadata["trace"])
	assert.NotContains(t, payload.Metadata, "decision_id")
	assert.NotContains(t, payload.Metadata, "session_id")

	routed.SessionID = "session-without-decision"
	_, err = h.client.ProxyRequest(context.Background(), routed, []byte(`{}`))
	assert.Error(t, err, "a half-set handoff identity must be refused")
}

// A client without the deployment's credential must not claim the attempt:
// the header is a claim, and the proxy believes it only when it names the
// secret it holds.
func TestProxyRequestWithoutTheCredentialClaimsNothing(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-1"}
	req, err := h.client.ProxyRequest(context.Background(), routed, []byte(`{}`))
	require.NoError(t, err, "the request was refused")
	assert.Empty(t, req.Header.Get("X-Quota-Router-Self-Reported"),
		"a client without the credential claims nothing")
}

// TestManualFallbackIgnoresCancellation is a regression test: a cancelled or
// timed-out caller must not be turned into a manual route, because the abandoned
// request would then continue down another path.
func TestManualFallbackIgnoresCancellation(t *testing.T) {
	h := newHarness(t)
	h.client.Manual = agent.ManualRoute{Alias: "cc-coding", Provider: "commandcode"}
	req := routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	}

	// A slow controller so the caller's own deadline is what expires.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()

	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{name: "cancelled", want: context.Canceled, ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // cancelled before the call, so no fallback is reachable
			return ctx, cancel
		}},
		{name: "deadline", want: context.DeadlineExceeded, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := *h.client
			c.ControllerURL = slow.URL
			ctx, cancel := tc.ctx()
			defer cancel()
			got, err := c.Route(ctx, req)
			require.Error(t, err, "route succeeded with manual %+v; a %s must not fall back", got, tc.name)
			assert.ErrorIs(t, err, tc.want)
			assert.NotErrorIs(t, err, agent.ErrControllerUnavailable, "err also claims the controller was unavailable")
		})
	}

	// A real connection failure still falls back, so the fix did not disable it.
	down := *h.client
	down.ControllerURL = "http://127.0.0.1:1"
	got, err := down.Route(context.Background(), req)
	require.NoError(t, err, "connection failure did not fall back")
	assert.True(t, got.Manual, "want the manual route")
	assert.Equal(t, "cc-coding", got.Alias, "want the manual route")
}

// TestRouteRejectsDecisionWithoutProvider: an alias with no provider cannot be
// reported, so it must fail at route time rather than at report time.
func TestRouteRejectsDecisionWithoutProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"decision":{"decision_id":"dec-1","selected_alias":"cc-coding","policy_version":"routing.v1"}}`)
	}))
	defer srv.Close()

	c := &agent.Client{ControllerURL: srv.URL, Token: contractToken}
	_, err := c.Route(context.Background(), routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "session-1",
		Capabilities: &routing.RequiredCapabilities{},
	})
	require.Error(t, err, "want a missing-provider error")
	assert.ErrorContains(t, err, "without a provider")
}

// --- harness ---------------------------------------------------------------

type harness struct {
	client *agent.Client
	store  *store.Store
	path   string
	proxy  *proxyStub

	mu       sync.Mutex
	received []string
}

// proxyStub is the LiteLLM stand-in: it records what the agent sent and answers
// one OpenAI-shaped completion with a usage object.
type proxyStub struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []proxyCall
}

type proxyCall struct {
	model     string
	requestID string
	prompt    string
	metadata  map[string]any
}

func (p *proxyStub) last() proxyCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) == 0 {
		return proxyCall{}
	}
	return p.calls[len(p.calls)-1]
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessInMode(t, settings.RoutingModeActive)
}

// newHarnessInMode builds the harness with the controller in the given routing
// mode. The mode decides whether the controller routes automatically, so a
// test about the agent's own behaviour needs a controller that answers the way
// the deployment does.
func newHarnessInMode(t *testing.T, mode settings.RoutingMode) *harness {
	t.Helper()
	ctx := context.Background()

	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err, "store.Open")
	t.Cleanup(func() { st.Close() })
	require.NoError(t, st.Migrate(ctx), "Migrate")

	h := &harness{
		store: st,
		path:  path,
		proxy: &proxyStub{},
	}
	h.proxy.srv = httptest.NewServer(http.HandlerFunc(h.proxy.handle))
	t.Cleanup(h.proxy.srv.Close)

	cfg := contractConfig()
	cfg.Routing.Mode = mode
	ctl := server.New(nil, server.Options{
		Config:    cfg,
		AuthToken: contractToken,
		Store:     st,
		Usage:     st,
	})
	// The recorder proves the criterion the hard way: whatever body reaches the
	// controller, the test can look for prompt content in it.
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.received = append(h.received, string(body))
		h.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		ctl.Handler().ServeHTTP(w, r)
	})
	ctlSrv := httptest.NewServer(recorder)
	t.Cleanup(ctlSrv.Close)

	h.client = &agent.Client{
		ControllerURL: ctlSrv.URL,
		ProxyURL:      h.proxy.srv.URL,
		Token:         contractToken,
		ProxyKey:      "proxy-key",
		HTTP:          &http.Client{Timeout: 5 * time.Second},
	}
	return h
}

func (h *harness) controllerBodies() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.received...)
}

const contractToken = "contract-token"

func contractConfig() config.Config {
	cfg := config.Default()
	on := true
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"cc-coding": {Model: "commandcode/glyph:free", Deployment: "openai/glyph:free", Enabled: &on, Capabilities: config.Capabilities{Streaming: config.CapabilitySupported, ToolCalling: config.CapabilitySupported}, Tasks: []string{"coding"}},
		"mm-fast":   {Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7", Enabled: &on, Capabilities: config.Capabilities{Streaming: config.CapabilitySupported}},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1}},
		"minimax":     {Priority: 2, Models: map[string]int{"mm-fast": 1}},
	}
	// The contract test exercises the policy route, so the deployment asks for
	// it explicitly: the safe default is manual.
	cfg.Routing.Mode = settings.RoutingModeActive
	return cfg
}

func (p *proxyStub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model    string         `json:"model"`
		Metadata map[string]any `json:"metadata"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	prompt := ""
	if len(req.Messages) > 0 {
		prompt = req.Messages[0].Content
	}
	p.mu.Lock()
	p.calls = append(p.calls, proxyCall{
		model: req.Model, requestID: r.Header.Get("X-Request-Id"), prompt: prompt, metadata: req.Metadata,
	})
	p.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1200,"completion_tokens":34}}`)
}

// seed makes one provider routable and fresh, the way polling would.
func (h *harness) seed(t *testing.T, provider string, state store.QuotaState, remaining float64) {
	t.Helper()
	limit := 100.0
	used := limit - remaining
	reset := time.Now().Add(time.Hour).UTC()
	now := time.Now().UTC()
	require.NoError(t, h.store.SavePollResult(context.Background(), store.PollResult{
		Provider: provider,
		Snapshot: store.QuotaSnapshot{
			Provider: provider, State: state, Source: "test", Confidence: store.Reported,
			ObservedAt: now,
			Windows:    []store.QuotaWindow{{Window: "5h", Limit: &limit, Used: &used, Remaining: &remaining, ResetAt: &reset}},
		},
		Health: store.HealthRecord{
			Provider: provider, State: store.Healthy, ObservedAt: now,
		},
		AttemptedAt: now,
		SuccessAt:   &now,
	}), "SavePollResult")
}

func (h *harness) decisionID(t *testing.T) string {
	t.Helper()
	recs, err := h.store.LatestRoutingDecisions(context.Background(), 1)
	require.NoError(t, err, "LatestRoutingDecisions")
	require.NotEmpty(t, recs, "LatestRoutingDecisions")
	return recs[0].DecisionID
}

func (h *harness) usageRow(t *testing.T) store.UsageRecord {
	t.Helper()
	rows := h.usageRows(t)
	require.NotEmpty(t, rows, "no usage row was stored")
	return rows[len(rows)-1]
}

func (h *harness) usageCount(t *testing.T) int {
	t.Helper()
	return len(h.usageRows(t))
}

// usageRows reads the table through its own connection, so the test observes
// what was persisted rather than what the handler returned.
func (h *harness) usageRows(t *testing.T) []store.UsageRecord {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+h.path+"?mode=ro")
	require.NoError(t, err, "open read-only")
	defer db.Close()
	rows, err := db.Query(`SELECT request_id, attempt, provider, model, input_tokens, output_tokens, input_provenance, output_provenance, source, outcome, error_class, stream_state, decision_id, task_class, route_source, latency_ms FROM usage_records ORDER BY id`)
	require.NoError(t, err, "query usage_records")
	defer rows.Close()
	var out []store.UsageRecord
	for rows.Next() {
		var u store.UsageRecord
		var reqID, model, inProv, outProv, source, outcome, errorClass, streamState, decisionID, taskClass, routeSource *string
		require.NoError(t, rows.Scan(&reqID, &u.Attempt, &u.Provider, &model, &u.InputTokens, &u.OutputTokens, &inProv, &outProv, &source, &outcome, &errorClass, &streamState, &decisionID, &taskClass, &routeSource, &u.LatencyMS), "scan usage row")
		u.RequestID = deref(reqID)
		u.Model = deref(model)
		u.InputProvenance = store.TokenProvenance(deref(inProv))
		u.OutputProvenance = store.TokenProvenance(deref(outProv))
		u.Source = deref(source)
		u.Outcome = store.Outcome(deref(outcome))
		u.ErrorClass = store.ErrorClass(deref(errorClass))
		u.StreamState = store.StreamState(deref(streamState))
		u.DecisionID = deref(decisionID)
		u.TaskClass = deref(taskClass)
		u.RouteSource = store.RouteSource(deref(routeSource))
		out = append(out, u)
	}
	require.NoError(t, rows.Err(), "iterate usage rows")
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// A call that failed on the wire is still an attempt: without it the usage
// history would show a request that apparently never happened, while the
// provider may well have served it. The attempt says so, and it is reportable.
func TestFailedCallAfterDispatchIsAmbiguousAndReportable(t *testing.T) {
	h := newHarness(t)
	// A proxy that takes the request and then drops the connection: nothing
	// says whether the provider answered it.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer broken.Close()

	c := *h.client
	c.ProxyURL = broken.URL
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-1"}
	_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err == nil {
		t.Fatal("the failed call was reported as a success")
	}
	if attempt.Outcome != agent.OutcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q", attempt.Outcome, agent.OutcomeAmbiguous)
	}
	if attempt.ErrorClass != agent.ErrorNetwork {
		t.Fatalf("error class = %q, want %q", attempt.ErrorClass, agent.ErrorNetwork)
	}
	if attempt.LatencyMS == nil {
		t.Fatal("the failed attempt carries no measurement")
	}

	// The attempt is reportable, and the stored event says what happened.
	if err := c.Report(context.Background(), routed, attempt); err != nil {
		t.Fatalf("Report: %v", err)
	}
	if row := h.usageRow(t); row.Outcome != store.OutcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q", row.Outcome, store.OutcomeAmbiguous)
	}
}

// A request that was only partly written is a maybe: the provider saw the
// request line and the headers, so it may have acted on them. The
// classification stays conservative.
func TestPartiallyWrittenRequestIsAmbiguous(t *testing.T) {
	h := newHarness(t)
	// The proxy takes the request line and the headers and then closes: the
	// body never arrives.
	partial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer partial.Close()

	c := *h.client
	c.ProxyURL = partial.URL
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-4"}
	// A body larger than the socket buffers, so the write cannot finish.
	body := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("x", 4<<20) + `"}]}`)
	_, attempt, err := c.ChatAttempt(context.Background(), routed, body)
	if err == nil {
		t.Fatal("the failed call was reported as a success")
	}
	if attempt.Outcome != agent.OutcomeAmbiguous {
		t.Fatalf("outcome = %q, want %q", attempt.Outcome, agent.OutcomeAmbiguous)
	}
}

// A failure that happened before the request was sent is not a maybe: nothing
// was dispatched, so the attempt failed.
func TestFailureBeforeDispatchIsNotAmbiguous(t *testing.T) {
	h := newHarness(t)
	c := *h.client
	// Nothing listens there: the connection fails before the request is
	// written.
	c.ProxyURL = "http://127.0.0.1:1"
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-2"}
	_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
	if err == nil {
		t.Fatal("the failed call was reported as a success")
	}
	if attempt.Outcome == agent.OutcomeAmbiguous {
		t.Fatal("a failure before the request was sent was called ambiguous")
	}
	if attempt.Outcome != agent.OutcomeFailedBeforeFirstToken {
		t.Fatalf("outcome = %q, want %q", attempt.Outcome, agent.OutcomeFailedBeforeFirstToken)
	}

	// A request that was never built fails the same way: nothing was sent.
	unconfigured := *h.client
	unconfigured.ProxyURL = ""
	_, attempt, err = unconfigured.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
	if err == nil {
		t.Fatal("the unconfigured proxy was reported as a success")
	}
	if attempt.Outcome != agent.OutcomeFailedBeforeFirstToken {
		t.Fatalf("outcome = %q, want %q", attempt.Outcome, agent.OutcomeFailedBeforeFirstToken)
	}
	if attempt.ErrorClass != agent.ErrorInvalidRequest {
		t.Fatalf("error class = %q, want %q", attempt.ErrorClass, agent.ErrorInvalidRequest)
	}
}

// A failed report must not replace the reason the call failed: the caller has
// to learn both.
func TestReportFailureDoesNotReplaceTheProxyError(t *testing.T) {
	h := newHarness(t)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()

	c := *h.client
	c.ControllerURL = failing.URL
	c.ProxyURL = "http://127.0.0.1:1"

	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-3"}
	_, attempt, callErr := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
	if callErr == nil {
		t.Fatal("the failed call was reported as a success")
	}
	err := c.ReportAttempt(context.Background(), routed, attempt, callErr)
	if err == nil {
		t.Fatal("the failed report was reported as a success")
	}
	if !errors.Is(err, callErr) {
		t.Fatalf("err = %v, want the proxy error to survive it", err)
	}
}

// A provider that answers with an error status is a failed attempt with a
// known reason: the status says why, and the attempt says so in the same
// bounded vocabulary a transport failure uses. The provider's own message is
// never read and never stored.
func TestHTTPFailuresAreClassified(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusTooManyRequests, agent.ErrorRateLimited},
		{http.StatusUnauthorized, agent.ErrorAuth},
		{http.StatusForbidden, agent.ErrorAuth},
		{http.StatusInternalServerError, agent.ErrorProvider},
		{http.StatusServiceUnavailable, agent.ErrorProvider},
	} {
		t.Run(tc.want, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"code":"provider_code","message":"sk-secret-key"}}`)
			}))
			defer srv.Close()

			c := *h.client
			c.ProxyURL = srv.URL
			routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-" + strconv.Itoa(tc.status)}
			reply, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
			require.NoError(t, err, "an error status is an answer, not a transport failure")
			assert.Equal(t, tc.want, attempt.ErrorClass, "want the class of the status")
			assert.Equal(t, agent.OutcomeFailedBeforeFirstToken, attempt.Outcome, "want the existing outcome")
			assert.Equal(t, tc.want, reply.ErrorClass, "want the class on the reply too")

			// The report carries the class, and nothing of the message.
			require.NoError(t, c.Report(context.Background(), routed, attempt), "Report")
			row := h.usageRow(t)
			assert.Equal(t, store.ErrorClass(tc.want), row.ErrorClass, "want the class stored")
		})
	}
}

// The counts of one attempt can come from two different channels: the store
// keeps them apart, and the agent must be able to say so.
func TestMixedProvenanceSurvivesTheReport(t *testing.T) {
	h := newHarness(t)
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-mixed"}
	in, out := 11, 7

	// One channel per count.
	require.NoError(t, h.client.Report(context.Background(), routed, agent.Attempt{
		Number: 1, Outcome: agent.OutcomeSuccess,
		InputTokens: &in, OutputTokens: &out,
		InputProvenance:  agent.ProvenanceProviderReported,
		OutputProvenance: agent.ProvenanceProxyReported,
	}), "Report")
	row := h.usageRow(t)
	assert.Equal(t, store.TokenProviderReported, row.InputProvenance, "want the input channel kept")
	assert.Equal(t, store.TokenProxyReported, row.OutputProvenance, "want the output channel kept")

	// One channel for the whole attempt is still the simple case.
	require.NoError(t, h.client.Report(context.Background(),
		agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-common"},
		agent.Attempt{
			Number: 1, Outcome: agent.OutcomeSuccess,
			InputTokens: &in, OutputTokens: &out,
			Provenance: agent.ProvenanceProxyReported,
		}), "Report")
	rows := h.usageRows(t)
	last := rows[len(rows)-1]
	assert.Equal(t, store.TokenProxyReported, last.InputProvenance, "want the common channel on the input count")
	assert.Equal(t, store.TokenProxyReported, last.OutputProvenance, "want the common channel on the output count")
}

// A response that stops before its end is not a maybe: the provider answered
// the request, so nobody has to guess whether it was served. Only the
// completeness of the answer is missing, and that is what the attempt says.
func TestTruncatedResponseIsServedButIncomplete(t *testing.T) {
	h := newHarness(t)
	// A proxy that answers 200 and then cuts the body off.
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "128")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"he`)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer cut.Close()

	c := *h.client
	c.ProxyURL = cut.URL
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-cut"}
	_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
	require.Error(t, err, "a cut body is a failed call")
	assert.NotEqual(t, agent.OutcomeAmbiguous, attempt.Outcome, "the provider answered, so the attempt is not a maybe")
	assert.Equal(t, agent.OutcomePartialStream, attempt.Outcome, "want the outcome for an answer that stopped")
	assert.Equal(t, agent.StreamInterrupted, attempt.StreamState, "want the stream state of a stopped response")
	assert.Equal(t, agent.ErrorNetwork, attempt.ErrorClass, "want the class of a broken connection")
	require.NotNil(t, attempt.LatencyMS, "the failed attempt carries no measurement")

	// The report keeps that meaning.
	require.NoError(t, c.Report(context.Background(), routed, attempt), "Report")
	row := h.usageRow(t)
	assert.Equal(t, store.OutcomePartialStream, row.Outcome, "want the outcome stored")
	assert.Equal(t, store.StreamInterrupted, row.StreamState, "want the stream state stored")
}

// A reply is a non-streaming response, so the attempt knows it: the state is
// not a guess, and an empty state stays reserved for reporters that really do
// not know.
func TestReplyKnowsItDidNotStream(t *testing.T) {
	reply := agent.Reply{Status: http.StatusOK, Outcome: agent.OutcomeSuccess}
	assert.Equal(t, agent.StreamNotStreamed, reply.Attempt(1).StreamState, "want the known state")
}

// bodySignal reports when the client starts reading a response body, so a test
// can act at a known point instead of guessing how long the header round trip
// takes.
type bodySignal struct {
	base http.RoundTripper
	read chan struct{}
	once sync.Once
}

func (t *bodySignal) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &signalBody{ReadCloser: resp.Body, signal: t}
	return resp, nil
}

type signalBody struct {
	io.ReadCloser
	signal *bodySignal
}

func (b *signalBody) Read(p []byte) (int, error) {
	b.signal.once.Do(func() { close(b.signal.read) })
	return b.ReadCloser.Read(p)
}

// A caller that walks away while the body is still arriving cancelled the
// call: that is not an interrupted response, and it carries no failure class.
func TestCancelledBodyReadIsCancelled(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	// The proxy answers and then stops, so the body never arrives.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)

	read := make(chan struct{})
	c := *h.client
	c.ProxyURL = srv.URL
	c.HTTP = &http.Client{Timeout: 5 * time.Second, Transport: &bodySignal{base: http.DefaultTransport, read: read}}
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-cancel"}
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		attempt agent.Attempt
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, attempt, err := c.ChatAttempt(ctx, routed, []byte(`{"messages":[]}`))
		done <- result{attempt: attempt, err: err}
	}()
	// The client has the headers and is waiting for the body: now the caller
	// walks away.
	<-read
	cancel()
	got := <-done

	require.Error(t, got.err, "a cancelled call is a failed call")
	assert.Equal(t, agent.OutcomeCancelled, got.attempt.Outcome, "want the cancellation, not an interrupted response")
	assert.Equal(t, agent.StreamInterrupted, got.attempt.StreamState, "want the state of a response that stopped")
	assert.Empty(t, got.attempt.ErrorClass, "a cancellation carries no failure class")

	require.NoError(t, c.Report(context.Background(), routed, got.attempt), "Report")
	row := h.usageRow(t)
	assert.Equal(t, store.OutcomeCancelled, row.Outcome, "want the outcome stored")
	assert.Empty(t, string(row.ErrorClass), "want no class stored")
}

// A deadline that expires while the body is arriving cuts the answer short,
// and the reason is the deadline rather than the network.
func TestDeadlineDuringBodyReadIsATimeout(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)

	read := make(chan struct{})
	c := *h.client
	c.ProxyURL = srv.URL
	c.HTTP = &http.Client{Timeout: 5 * time.Second, Transport: &bodySignal{base: http.DefaultTransport, read: read}}
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-deadline"}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	type result struct {
		attempt agent.Attempt
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, attempt, err := c.ChatAttempt(ctx, routed, []byte(`{"messages":[]}`))
		done <- result{attempt: attempt, err: err}
	}()
	<-read
	got := <-done

	require.Error(t, got.err, "an expired deadline is a failed call")
	assert.Equal(t, agent.OutcomePartialStream, got.attempt.Outcome, "want the outcome for an answer that stopped")
	assert.Equal(t, agent.StreamInterrupted, got.attempt.StreamState, "want the state of a response that stopped")
	assert.Equal(t, agent.ErrorTimeout, got.attempt.ErrorClass, "want the class of the deadline")
}

// A response this client refuses to read is not an interrupted upstream
// response: the provider answered, and the attempt produced no output.
func TestOversizedResponseIsRefusedNotInterrupted(t *testing.T) {
	h := newHarness(t)
	big := bytes.Repeat([]byte("x"), 9<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(big)
	}))
	defer srv.Close()

	c := *h.client
	c.ProxyURL = srv.URL
	routed := agent.Routed{Alias: "cc-coding", Provider: "commandcode", RequestID: "req-big"}
	_, attempt, err := c.ChatAttempt(context.Background(), routed, []byte(`{"messages":[]}`))
	require.Error(t, err, "a refused response is a failed call")
	assert.Equal(t, agent.OutcomeFailedBeforeFirstToken, attempt.Outcome, "want the outcome of an attempt that produced no output")
	assert.Equal(t, agent.StreamNotStreamed, attempt.StreamState, "want the state of a non-streaming response")
	assert.Equal(t, agent.ErrorUnknown, attempt.ErrorClass, "want the class of a refusal of our own")

	require.NoError(t, c.Report(context.Background(), routed, attempt), "Report")
	row := h.usageRow(t)
	assert.Equal(t, store.OutcomeFailedBeforeFirstToken, row.Outcome, "want the outcome stored")
	assert.Equal(t, store.StreamNotStreamed, row.StreamState, "want the stream state stored")
	assert.Equal(t, store.ErrorUnknown, row.ErrorClass, "want the class stored")
}
