//go:build e2e

// Command agentprobe runs the agent lifecycle from inside the compose network.
//
// Issue #76 asks for both agent topologies: the agent on the host, which the
// smoke test drives through the published loopback ports, and the agent on the
// compose network, which reaches the deployment through the internal service
// addresses. A service name does not resolve on the host, so the second
// topology needs a client inside the network. This is that client.
//
// It is the same client the host scenarios use (internal/agent), so both
// topologies run the same contract: route, call the proxy with the alias the
// route returned, report the attempt. The probe prints one JSON line and exits
// non-zero when a step fails, so the test can name the step that failed.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// session is the session the probe routes with. It is one of its own, so the
// run leaves no session of the operator's behind.
const session = "e2e-session-internal"

// result is what the probe reports to the test.
type result struct {
	// Alias is the catalogue alias the route returned. The probe called the
	// proxy with it.
	Alias string `json:"alias"`
	// Provider is the provider the alias belongs to. The usage report names
	// it, so the test can match the stored row.
	Provider string `json:"provider"`
	// DecisionID and RequestID correlate the route, the call and the report.
	DecisionID string `json:"decision_id"`
	RequestID  string `json:"request_id"`
	// Status is the status the proxy answered.
	Status int `json:"status"`
	// Outcome is the class of the attempt the report carried.
	Outcome string `json:"outcome"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agentprobe:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	prompt := os.Getenv("E2E_PROMPT")
	if prompt == "" {
		return fmt.Errorf("E2E_PROMPT is empty, the probe has nothing to send")
	}
	client := &agent.Client{
		ControllerURL: os.Getenv("E2E_CONTROLLER_URL"),
		ProxyURL:      os.Getenv("E2E_PROXY_URL"),
		Token:         settings.Secret(os.Getenv("E2E_TOKEN")),
		ProxyKey:      settings.Secret(os.Getenv("E2E_PROXY_KEY")),
		// The credential the proxy checks before it stays silent for this
		// client's own attempt.
		SelfReportedSecret: settings.Secret(os.Getenv("E2E_SELF_REPORTED_SECRET")),
		HTTP:               &http.Client{Timeout: 30 * time.Second},
	}

	routed, err := client.Route(ctx, routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    session,
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskRoutine,
	})
	if err != nil {
		return fmt.Errorf("route: %w", err)
	}

	// The client rewrites the model field with the alias the route returned, so
	// the body names no model of its own.
	body := []byte(`{"model":"","messages":[{"role":"user","content":"` + prompt + `"}]}`)
	reply, attempt, err := client.ChatAttempt(ctx, routed, body)
	if err != nil {
		return fmt.Errorf("chat: %w", err)
	}
	if err := client.Report(ctx, routed, attempt); err != nil {
		return fmt.Errorf("report: %w", err)
	}

	out, err := json.Marshal(result{
		Alias:      routed.Alias,
		Provider:   routed.Provider,
		DecisionID: routed.DecisionID,
		RequestID:  routed.RequestID,
		Status:     reply.Status,
		Outcome:    attempt.Outcome,
	})
	if err != nil {
		return fmt.Errorf("encode the result: %w", err)
	}
	// The marker tells the test which line carries the result: compose prints
	// its own lines around the output of the container.
	fmt.Println("AGENT-PROBE " + string(out))
	return nil
}
