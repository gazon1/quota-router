package agent_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The deployment identity of the alias of the test: the gateway resolves the
// model of a request by it, so the injector must hand it over unchanged.
const (
	testInstance   = "commandcode-account-a"
	testModel      = "stealth/glyph-cluster:free"
	testDeployment = testInstance + "/" + testModel
	testAlias      = "fast"
)

// The controller of the test is the real one: the server of the repository
// with one seeded alias, so the decision, its readback and its record are
// made by the code that ships and not by a double of it.
func realController(t *testing.T, token string) string {
	t.Helper()
	directory := t.TempDir()
	db, err := store.Open(store.Config{
		Path:        filepath.Join(directory, "controller.sqlite"),
		BusyTimeout: 5 * time.Second,
	}, slog.Default())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Migrate(context.Background()))

	now := time.Now().UTC()
	limit, remaining := 100.0, 80.0
	require.NoError(t, db.SavePollResult(context.Background(), store.PollResult{
		Provider: testInstance,
		Snapshot: store.QuotaSnapshot{
			Provider: testInstance, State: store.QuotaAvailable, Source: "test",
			Confidence: store.Reported, ObservedAt: now,
			Windows: []store.QuotaWindow{{Window: "requests", Limit: &limit, Remaining: &remaining}},
		},
		Health:      store.HealthRecord{Provider: testInstance, State: store.Healthy, ObservedAt: now},
		AttemptedAt: now,
		SuccessAt:   &now,
	}))

	cfg := config.Default()
	cfg.Routing.Mode = settings.RoutingModeManual
	on := true
	cfg.Catalogue.Aliases = map[string]config.Model{
		testAlias: {
			Model:      testDeployment,
			Deployment: testDeployment,
			Enabled:    &on,
			Capabilities: config.Capabilities{
				Streaming: config.CapabilitySupported, ToolCalling: config.CapabilitySupported,
			},
		},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		testInstance: {Priority: 1, Models: map[string]int{testAlias: 1}},
	}

	srv := server.New(nil, server.Options{Config: cfg, AuthToken: token, Store: db, Usage: db})
	t.Cleanup(srv.Close)
	httpServer := httptest.NewServer(srv.Handler())
	t.Cleanup(httpServer.Close)
	return httpServer.URL
}

// The injector asks the real controller for a decision and hands the request
// to the gateway with the identity of that decision: the deployment identity
// of the alias, the decision id and the session of the request.
func TestTheInjectorWorksAgainstTheRealController(t *testing.T) {
	const token = "controller-token"
	controllerURL := realController(t, token)

	gateway := &gateway{}
	server := httptest.NewServer(gateway.handler())
	t.Cleanup(server.Close)

	injector := &agent.Injector{
		ControllerURL: controllerURL,
		Token:         token,
		GatewayURL:    server.URL,
		VirtualKey:    "vk-1",
		SessionID:     "session-1",
	}

	req, err := injector.Inject(context.Background(), []byte(chatBody), "session-1")
	require.NoError(t, err)

	assert.Equal(t, "/v1/chat/completions", req.URL.Path)
	assert.Equal(t, "vk-1", req.Header.Get(agent.VirtualKeyHeader))
	assert.NotEmpty(t, req.Header.Get(agent.DecisionHeader), "the request carries no decision")
	assert.Equal(t, "session-1", req.Header.Get(agent.SessionHeader))

	// The model of the request is the deployment identity the decision named:
	// the gateway resolves the model by it and by nothing else.
	payload, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	var body struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal(payload, &body))
	assert.Equal(t, testDeployment, body.Model)
}

// The injector refuses a request the real controller does not route, and the
// gateway is never called: a refusal is not a fallback.
func TestTheInjectorFailsClosedAgainstTheRealController(t *testing.T) {
	const token = "controller-token"
	controllerURL := realController(t, token)

	gateway := &gateway{}
	server := httptest.NewServer(gateway.handler())
	t.Cleanup(server.Close)

	injector := &agent.Injector{
		ControllerURL: controllerURL,
		Token:         token,
		GatewayURL:    server.URL,
		VirtualKey:    "vk-1",
		SessionID:     "session-1",
	}

	_, err := injector.Inject(context.Background(), []byte(`{"model":"no-such-alias","messages":[]}`), "session-1")
	require.Error(t, err, "the injector routed a request the controller refused")
	assert.Equal(t, 0, gateway.calls, "the gateway was called for a refused request")
}
