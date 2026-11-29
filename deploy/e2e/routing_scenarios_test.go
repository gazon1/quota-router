//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// scenarioRoutingMetadata proves that the routing request carries metadata
// only: the prompt never leaves the agent.
func scenarioRoutingMetadata(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	rec := newRecorder(t, run.cfg.controllerURL)
	c := &agent.Client{ControllerURL: rec.server.URL, Token: settings.Secret(run.cfg.token)}
	routed, err := c.Route(ctx, routeRequest("e2e-session-metadata"))
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if routed.DecisionID == "" {
		t.Error("the route carried no decision id")
	}
	bodies := rec.bodies()
	if len(bodies) == 0 {
		t.Fatal("the recorder saw no routing request")
	}
	// One route, one request: a second request would be a second chance to
	// carry something the routing contract does not allow.
	if len(bodies) != 1 {
		t.Errorf("the controller was asked %d times, want exactly 1", len(bodies))
	}
	allowed := map[string]bool{
		"version": true, "session_id": true, "capabilities": true,
		"task_class": true, "preference": true, "override": true,
	}
	for i, body := range bodies {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatalf("decode the routing request %d: %v", i, err)
		}
		for name := range fields {
			if !allowed[name] {
				t.Errorf("routing request %d carried %q, which is not part of the routing contract", i, name)
			}
		}
		if strings.Contains(string(body), promptMarker) {
			t.Errorf("routing request %d carried the prompt", i)
		}
		// The whitelist says what may not come; this says what must. A
		// request without the metadata the acceptance criteria name would
		// still pass the whitelist, so the fields are checked by value.
		var sent struct {
			Version      int             `json:"version"`
			SessionID    string          `json:"session_id"`
			TaskClass    string          `json:"task_class"`
			Capabilities json.RawMessage `json:"capabilities"`
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Fatalf("decode the routing request %d: %v", i, err)
		}
		if sent.Version != routing.RouteRequestVersionV1 {
			t.Errorf("routing request %d carried version %d, want %d", i, sent.Version, routing.RouteRequestVersionV1)
		}
		if sent.SessionID != "e2e-session-metadata" {
			t.Errorf("routing request %d carried the session %q, want %q", i, sent.SessionID, "e2e-session-metadata")
		}
		if sent.TaskClass != string(routing.TaskRoutine) {
			t.Errorf("routing request %d carried the task class %q, want %q", i, sent.TaskClass, routing.TaskRoutine)
		}
		if len(sent.Capabilities) == 0 {
			t.Errorf("routing request %d carried no capabilities", i)
		}
	}
}

// scenarioRouteCallReport is the successful lifecycle: a route, a call
// through the proxy and a report the controller stores.
func scenarioRouteCallReport(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	run.waitQuotaState(t, "AVAILABLE")
	// The agent's traffic to the proxy goes through a recorder, so the
	// scenario sees the request that leaves the agent. The proxy serves
	// the model id and the routing alias under different names, and both
	// answer, so only this observation shows which name was sent.
	rec := newRecorder(t, run.cfg.proxyURL)
	c := run.newClient(false)
	c.ProxyURL = rec.server.URL
	routed, err := c.Route(ctx, routeRequest("e2e-session-success"))
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if routed.Alias != alias {
		t.Errorf("the route selected %q, want %q", routed.Alias, alias)
	}
	if routed.Provider != providerName {
		t.Errorf("the route selected provider %q, want %q", routed.Provider, providerName)
	}
	if routed.DecisionID == "" || routed.RequestID == "" {
		t.Errorf("the route carried no ids: %+v", routed)
	}
	// The provider's own view of the call is in the double's call log.
	upstreamBefore := len(run.calls(t))
	reply, attempt, err := c.ChatAttempt(ctx, routed, chatBody())
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if reply.Status != http.StatusOK {
		t.Fatalf("the proxy answered %d", reply.Status)
	}
	// The model the agent sent is the alias the route returned, not the
	// model id behind it: that is the contract the agent relies on.
	sent := rec.bodies()
	if len(sent) != 1 {
		t.Errorf("the proxy saw %d requests, want exactly 1", len(sent))
	} else {
		var call struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(sent[0], &call); err != nil {
			t.Fatalf("decode the proxy request: %v", err)
		}
		if call.Model != routed.Alias {
			t.Errorf("the agent sent the model %q to the proxy, want the route's alias %q", call.Model, routed.Alias)
		}
	}
	// The provider is asked for the model behind the alias, not for the
	// alias: the proxy resolves the name the agent sent.
	upstream := run.calls(t)[upstreamBefore:]
	if len(upstream) == 0 {
		t.Errorf("the provider saw no call")
	} else {
		for _, c := range upstream {
			if c.Model != upstreamModel {
				t.Errorf("the provider was asked for the model %q, want %q", c.Model, upstreamModel)
			}
		}
	}
	// The provider's answer comes back through the proxy. It must not
	// carry the prompt or a credential back to the caller.
	for i, answer := range rec.answers() {
		assertNoSecret(t, fmt.Sprintf("the proxy answer %d", i), answer)
	}
	if reply.Outcome != agent.OutcomeSuccess {
		t.Errorf("the attempt outcome is %q, want %q", reply.Outcome, agent.OutcomeSuccess)
	}
	if reply.Usage == nil || reply.Usage.InputTokens == nil || *reply.Usage.InputTokens != 11 {
		t.Errorf("the proxy reported no prompt token count: %+v", reply.Usage)
	}
	if reply.Usage == nil || reply.Usage.OutputTokens == nil || *reply.Usage.OutputTokens != 7 {
		t.Errorf("the proxy reported no completion token count: %+v", reply.Usage)
	}
	attempt.Number = 1
	if err := c.Report(ctx, routed, attempt); err != nil {
		t.Fatalf("report: %v", err)
	}
	// The same attempt reported twice is one stored event.
	if err := c.Report(ctx, routed, attempt); err != nil {
		t.Fatalf("repeat report: %v", err)
	}
	if !run.decisionOnRecord(t, ctx, routed.DecisionID) {
		t.Errorf("the decision %q is not on record", routed.DecisionID)
	}
	run.ev.controllerRouted = routed
}

// scenarioControllerOutage stops the controller and proves that the
// deployment fails closed while the proxy keeps serving.
func scenarioControllerOutage(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	run.mustCompose(t, "stop", "quota-controller")
	run.waitController(t, false)
	c := run.newClient(false)
	if _, err := c.Route(ctx, routeRequest("e2e-session-outage")); !errors.Is(err, agent.ErrControllerUnavailable) {
		t.Fatalf("an outage must fail closed, got %v", err)
	}
	// The proxy is independent: the deployment keeps serving traffic.
	if !run.proxyServes(t, ctx) {
		t.Fatal("the proxy stopped serving when the controller stopped")
	}
}

// scenarioManualRoute proves that the explicit manual route serves the
// traffic while the controller is down.
func scenarioManualRoute(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	c := run.newClient(true)
	routed, err := c.Route(ctx, routeRequest("e2e-session-manual"))
	if err != nil {
		t.Fatalf("the manual route must answer during an outage: %v", err)
	}
	if !routed.Manual {
		t.Error("the manual route was not marked manual")
	}
	if routed.DecisionID != "" {
		t.Errorf("a manual route carries no decision id, got %q", routed.DecisionID)
	}
	if routed.Alias != alias || routed.Provider != providerName {
		t.Errorf("the manual route is %+v, want the configured alias and provider", routed)
	}
	reply, attempt, err := c.ChatAttempt(ctx, routed, chatBody())
	if err != nil {
		t.Fatalf("the proxy must serve during a controller outage: %v", err)
	}
	if reply.Status != http.StatusOK {
		t.Fatalf("the proxy answered %d during the outage", reply.Status)
	}
	// The report cannot be delivered while the controller is down, and the
	// client says so instead of pretending it was recorded.
	attempt.Number = 1
	if err := c.Report(ctx, routed, attempt); err == nil {
		t.Error("a usage report to a stopped controller must fail")
	}
	run.ev.manualRouted, run.ev.manualAttempt = routed, attempt
}

// scenarioControllerRestart starts the controller again and proves that it
// comes back with the state it had before the outage.
func scenarioControllerRestart(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	run.mustCompose(t, "start", "quota-controller")
	run.waitController(t, true)
	run.waitQuotaState(t, "AVAILABLE")
	c := run.newClient(false)
	routed, err := c.Route(ctx, routeRequest("e2e-session-restart"))
	if err != nil {
		t.Fatalf("routing must work again after the restart: %v", err)
	}
	if routed.DecisionID == "" {
		t.Error("the route after the restart carried no decision id")
	}
	// The decision from before the restart is still on record: the state
	// lives in SQLite, not in the process.
	if !run.decisionOnRecord(t, ctx, run.ev.controllerRouted.DecisionID) {
		t.Errorf("the decision %q did not survive the restart", run.ev.controllerRouted.DecisionID)
	}
	// The manual attempt is reported now that the controller is back, so
	// the manual row becomes visible in the accounting.
	if err := c.Report(ctx, run.ev.manualRouted, run.ev.manualAttempt); err != nil {
		t.Fatalf("report the manual attempt: %v", err)
	}
}
