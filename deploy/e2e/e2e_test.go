//go:build e2e

// Package e2e drives the deployed quota-router the way an agent does and
// asserts what the deployment has to guarantee (issue #76).
//
// The deployment under test is the production one - the production controller
// image and the pinned LiteLLM image - with a provider double in place of a
// real provider, so every answer is deterministic and no provider key is
// needed. deploy/e2e/run-e2e.sh starts it and runs this package.
//
// The build tag keeps the scenarios out of the ordinary test run: they need
// Docker and a running deployment.
package e2e

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

const (
	// alias is the catalogue alias the controller returns. The agent calls the
	// proxy with the alias the controller returned (docs/agent-integration.md),
	// so the proxy serves it as a model name of its own.
	alias = "fast"
	// providerName is the provider the alias belongs to.
	providerName = "minimax"
	// upstreamModel is the model the provider is asked for. The proxy serves
	// the alias and the model id under different names, so the provider sees
	// the model id behind the alias. The double records only a name from its
	// allowlist, so this is the only model name the call log can hold.
	upstreamModel = "MiniMax-M2.7"
	// promptMarker is the marker the test looks for when it asserts that no
	// prompt reached the controller, the logs or the database.
	promptMarker = "e2e-secret-prompt-9f3a"
	// dbPathInContainer is where the controller keeps its database.
	dbPathInContainer = "/var/lib/quota-router"
	// callbackRequestID and callbackDecisionID are the identity of the
	// request the proxy's callback shim reports (issue #69). They are the
	// shim's own, so the row they produce is a row of its own.
	callbackRequestID  = "e2e-callback-request"
	callbackDecisionID = "e2e-callback-decision"
	// interruptedRequestID and cancelledRequestID are the identities of the
	// two streaming scenarios: a stream that broke after a chunk and a
	// caller that walked away in the middle of one. Their rows are rows of
	// the proxy's callback channel as well.
	interruptedRequestID = "e2e-interrupted-request"
	cancelledRequestID   = "e2e-cancelled-request"
)

// forbiddenSecrets are the strings that must not reach a log, a database or a
// payload: the prompt the test sends, the proxy key and the controller token.
var forbiddenSecrets = []string{
	promptMarker, "sk-e2e-master-key", "sk-e2e-stub-key", "e2e-controller-token",
}

// assertNoSecret fails when a payload carries the prompt or a credential. The
// provider's answer comes back through the proxy, so the payload the caller
// sees is part of what the deployment must keep clean.
func assertNoSecret(t *testing.T, what string, payload []byte) {
	t.Helper()
	for _, secret := range forbiddenSecrets {
		if strings.Contains(string(payload), secret) {
			t.Errorf("%s carries %q", what, secret)
		}
	}
}

// smokeHTTP is the client the scenarios' own requests use.
//
// It has a timeout of its own: a deployment that accepts the connection and
// then stalls must fail the scenario, not hold the run until the global test
// timeout. The agent client has its own timeout, but that one covers the
// route, the proxy call and the report only.
var smokeHTTP = &http.Client{Timeout: 10 * time.Second}

var (
	controllerURL string
	proxyURL      string
	// controllerAddr and proxyAddr are the host:port the two APIs are
	// published on. The network boundary is about them.
	controllerAddr string
	proxyAddr      string
	token          string
	proxyKey       string
	project        string
	baseFile       string
	overrideFile   string
	deployDir      string
)

func TestMain(m *testing.M) {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: cannot determine the working directory:", err)
		os.Exit(1)
	}
	deployDir = filepath.Join(wd, "..")
	baseFile = filepath.Join(deployDir, "compose.yaml")
	overrideFile = filepath.Join(wd, "compose.e2e.yaml")
	project = envOr("E2E_COMPOSE_PROJECT", "quota-router-e2e")
	controllerURL = envOr("E2E_CONTROLLER_URL", "http://127.0.0.1:8080")
	proxyURL = envOr("E2E_PROXY_URL", "http://127.0.0.1:4000")
	token = envOr("E2E_TOKEN", "e2e-controller-token")
	proxyKey = envOr("E2E_PROXY_KEY", "sk-e2e-master-key")
	controllerAddr = hostPort(controllerURL)
	proxyAddr = hostPort(proxyURL)
	os.Exit(m.Run())
}

// hostPort is the address an endpoint is published on.
func hostPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: parse the endpoint", raw, err)
		os.Exit(1)
	}
	return u.Host
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestDeploymentSmoke walks the deployment through the scenarios it has to
// survive. The subtests run in order, because each one leaves the deployment
// in the state the next one expects.
func TestDeploymentSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	var (
		controllerRouted agent.Routed
		manualRouted     agent.Routed
		manualAttempt    agent.Attempt
		// networkAgent is what the agent inside the compose network reported,
		// so the accounting can be checked against it as well.
		networkAgent probeResult
		// reported holds the provider failures the client reported, so the
		// accounting can be checked against them.
		reported []reportedFailure
	)

	t.Run("the routing request carries metadata only", func(t *testing.T) {
		rec := newRecorder(t, controllerURL)
		c := &agent.Client{ControllerURL: rec.server.URL, Token: settings.Secret(token)}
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
	})

	t.Run("a route, a call and a report", func(t *testing.T) {
		waitQuotaState(t, "AVAILABLE")
		// The agent's traffic to the proxy goes through a recorder, so the
		// scenario sees the request that leaves the agent. The proxy serves
		// the model id and the routing alias under different names, and both
		// answer, so only this observation shows which name was sent.
		rec := newRecorder(t, proxyURL)
		c := newClient(false)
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
		upstreamBefore := len(calls(t))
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
		upstream := calls(t)[upstreamBefore:]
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
		if !decisionOnRecord(t, ctx, routed.DecisionID) {
			t.Errorf("the decision %q is not on record", routed.DecisionID)
		}
		controllerRouted = routed
	})

	t.Run("the proxy callback reports the attempt", func(t *testing.T) {
		// A request that carries its identity in the metadata is reported by
		// the proxy's callback shim (issue #69): the shim posts one report
		// per terminal event, and the controller stores it as a row of its
		// own. The agent's own channel is a different one, so this request
		// is a request of its own and not a second report of the agent's.
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],`+
			`"metadata":{"request_id":%q,"attempt":1,"decision_id":%q,"provider":%q,"task_class":"routine"}}`,
			alias, promptMarker, callbackRequestID, callbackDecisionID, providerName)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build the proxy request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+proxyKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := smokeHTTP.Do(req)
		if err != nil {
			t.Fatalf("call the proxy: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("the proxy answered %d", resp.StatusCode)
		}
		// The shim posts its report in the background, so the row appears a
		// moment after the call.
		waitUsageRow(t, callbackRequestID)
	})

	t.Run("an interrupted stream is reported as a partial stream", func(t *testing.T) {
		// The provider's stream breaks after it delivered a chunk. The caller
		// got part of the answer, so the row has to say that: the attempt
		// neither succeeded nor failed before its first token.
		setMode(t, "streamcut")
		defer setMode(t, "ok")
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true,`+
			`"metadata":{"request_id":%q,"attempt":1,"provider":%q}}`,
			alias, promptMarker, interruptedRequestID, providerName)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build the proxy request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+proxyKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := smokeHTTP.Do(req)
		if err != nil {
			t.Fatalf("call the proxy: %v", err)
		}
		// The answer is broken by the scenario, so only its status is read.
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		// The shim posts its report in the background, so the row appears a
		// moment after the call.
		waitUsageRow(t, interruptedRequestID)
	})

	t.Run("a caller that walks away is reported as a cancellation", func(t *testing.T) {
		// The caller stops reading and closes the connection in the middle of
		// the stream. The provider did not fail: the caller went away, so
		// the row has to say that and not count a success.
		setMode(t, "stream")
		defer setMode(t, "ok")
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true,`+
			`"metadata":{"request_id":%q,"attempt":1,"provider":%q}}`,
			alias, promptMarker, cancelledRequestID, providerName)
		req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build the proxy request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+proxyKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := smokeHTTP.Do(req)
		if err != nil {
			t.Fatalf("call the proxy: %v", err)
		}
		// One chunk is enough to know that the stream is under way; the
		// caller walks away in the middle of it.
		if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
			t.Fatalf("read the first chunk: %v", err)
		}
		resp.Body.Close()
		cancel()
		waitUsageRow(t, cancelledRequestID)
	})

	t.Run("the call log keeps no untrusted request field", func(t *testing.T) {
		// A request may carry anything in its model field and any path at
		// all, so the double must not write those fields down: only a model
		// the deployment expects and a path the double answers are kept,
		// everything else is recorded as a placeholder. The paths are matched
		// exactly, so a path that merely ends in a documented path is a
		// different path and is refused; the answer to it must not repeat
		// the path back either, otherwise the marker travels from the
		// request into the client logs.
		script := `import json, urllib.error, urllib.request
BASE = "http://127.0.0.1:8081"
def post(path, model):
    req = urllib.request.Request(
        BASE + path,
        data=json.dumps({"model": model, "messages": []}).encode(),
        headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()
def get(path):
    try:
        with urllib.request.urlopen(BASE + path) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()
for name, path, model in (
        ("chat", "/v1/chat/completions", "` + promptMarker + `"),
        ("lookalike", "/v1/` + promptMarker + `/chat/completions", "` + upstreamModel + `")):
    code, body = post(path, model)
    print(name, code)
    print(name + "_body", body)
code, body = get("/v1/` + promptMarker + `")
print("unknown", code)
print("unknown_body", body)`
		before := len(calls(t))
		out, err := compose(t, "exec", "-T", "provider-double", "python3", "-c", script)
		if err != nil {
			t.Fatalf("send the requests with untrusted fields: %v\n%s", err, out)
		}
		// The documented path is served.
		if !strings.Contains(out, "chat 200") {
			t.Errorf("the documented path was not served: %q", strings.TrimSpace(out))
		}
		// A path that only ends in the documented path is a different path:
		// the double must refuse it instead of answering it.
		if !strings.Contains(out, "lookalike 404") {
			t.Errorf("the double served a path that only ends in the documented path: %q", strings.TrimSpace(out))
		}
		// An unknown path is refused as well.
		if !strings.Contains(out, "unknown 404") {
			t.Errorf("the double served an unknown path: %q", strings.TrimSpace(out))
		}
		if strings.Contains(out, promptMarker) {
			t.Errorf("the answer to an unknown path carries %q", promptMarker)
		}
		data := callLog(t)
		if strings.Contains(data, promptMarker) {
			t.Errorf("the call log carries %q", promptMarker)
		}
		// The records have to be there: a log that holds nothing proves
		// nothing about the fields it left out.
		newCalls := calls(t)[before:]
		if len(newCalls) != 2 {
			t.Errorf("the call log holds %d records for the requests, want exactly 2", len(newCalls))
			return
		}
		if newCalls[0].Model != "unexpected" {
			t.Errorf("the call log records the model %q, want %q", newCalls[0].Model, "unexpected")
		}
		if newCalls[0].Path != "/v1/chat/completions" {
			t.Errorf("the call log records the path %q, want %q", newCalls[0].Path, "/v1/chat/completions")
		}
		if newCalls[1].Path != "other" {
			t.Errorf("the call log records the path %q, want %q", newCalls[1].Path, "other")
		}
		if newCalls[1].Model != upstreamModel {
			t.Errorf("the call log records the model %q, want %q", newCalls[1].Model, upstreamModel)
		}
	})

	t.Run("a controller outage fails closed", func(t *testing.T) {
		mustCompose(t, "stop", "quota-controller")
		waitController(t, false)
		c := newClient(false)
		if _, err := c.Route(ctx, routeRequest("e2e-session-outage")); !errors.Is(err, agent.ErrControllerUnavailable) {
			t.Fatalf("an outage must fail closed, got %v", err)
		}
		// The proxy is independent: the deployment keeps serving traffic.
		if !proxyServes(t, ctx) {
			t.Fatal("the proxy stopped serving when the controller stopped")
		}
	})

	t.Run("an explicit manual route serves the outage", func(t *testing.T) {
		c := newClient(true)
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
		manualRouted, manualAttempt = routed, attempt
	})

	t.Run("the controller restarts and keeps its state", func(t *testing.T) {
		mustCompose(t, "start", "quota-controller")
		waitController(t, true)
		waitQuotaState(t, "AVAILABLE")
		c := newClient(false)
		routed, err := c.Route(ctx, routeRequest("e2e-session-restart"))
		if err != nil {
			t.Fatalf("routing must work again after the restart: %v", err)
		}
		if routed.DecisionID == "" {
			t.Error("the route after the restart carried no decision id")
		}
		// The decision from before the restart is still on record: the state
		// lives in SQLite, not in the process.
		if !decisionOnRecord(t, ctx, controllerRouted.DecisionID) {
			t.Errorf("the decision %q did not survive the restart", controllerRouted.DecisionID)
		}
		// The manual attempt is reported now that the controller is back, so
		// the manual row becomes visible in the accounting.
		if err := c.Report(ctx, manualRouted, manualAttempt); err != nil {
			t.Fatalf("report the manual attempt: %v", err)
		}
	})

	t.Run("an unusable quota does not route", func(t *testing.T) {
		// The client carries a manual route, so this also proves that a policy
		// answer is never replaced by the manual fallback.
		c := newClient(true)
		for _, tc := range []struct {
			mode string
			want quotaStatus
			why  string
		}{
			{
				mode: "exhausted",
				want: quotaStatus{state: "EXHAUSTED", healthState: "HEALTHY"},
				why:  "the quota is exhausted",
			},
			{
				mode: "unknown",
				want: quotaStatus{state: "UNKNOWN", healthState: "DEGRADED", healthReason: "RATE_LIMITED"},
				why:  "the quota answer carries a business error",
			},
			{
				mode: "stale",
				want: quotaStatus{state: "UNKNOWN", healthState: "UNAVAILABLE", healthReason: "PROVIDER_ERROR"},
				why:  "the quota endpoint fails, so the last observation goes stale",
			},
		} {
			setMode(t, tc.mode)
			// The quota state alone cannot tell the two failure modes apart:
			// an unusable quota and a stale observation both read as
			// UNKNOWN, because neither observation is usable. The provider
			// health does tell them apart, and its reason only changes
			// after a poll in the new mode, so waiting for it proves the
			// mode was really exercised.
			waitQuota(t, tc.want)
			if _, err := c.Route(ctx, routeRequest("e2e-session-"+tc.mode)); !errors.Is(err, agent.ErrNoRoute) {
				t.Fatalf("%s: the route must not be granted, got %v", tc.why, err)
			}
		}
		setMode(t, "ok")
		waitQuotaState(t, "AVAILABLE")
	})

	t.Run("a provider failure is bounded and is not retried blindly", func(t *testing.T) {
		for _, tc := range providerFailures {
			t.Run(tc.mode, func(t *testing.T) {
				setMode(t, tc.mode)
				before := len(calls(t))
				// The proxy traffic goes through a recorder, so the payload of
				// the provider's refusal is visible: an upstream error must
				// not carry the prompt or a credential back to the caller.
				rec := newRecorder(t, proxyURL)
				c := newClient(false)
				c.ProxyURL = rec.server.URL
				routed, err := c.Route(ctx, routeRequest("e2e-session-"+tc.mode))
				if err != nil {
					t.Fatalf("route: %v", err)
				}
				reply, attempt, err := c.ChatAttempt(ctx, routed, chatBody())
				if err != nil && reply.Status == 0 {
					t.Fatalf("chat: %v", err)
				}
				if reply.Status >= 200 && reply.Status < 300 {
					t.Fatalf("the failed call was answered with %d", reply.Status)
				}
				// The failure has to be told apart from the other failures: an
				// authentication refusal, a rate limit and a provider outage
				// are different events, and an operator aggregates on them.
				if attempt.ErrorClass != tc.class {
					t.Errorf("the failure class is %q, want %q", attempt.ErrorClass, tc.class)
				}
				if attempt.Outcome != tc.outcome {
					t.Errorf("the attempt outcome is %q, want %q", attempt.Outcome, tc.outcome)
				}
				for i, answer := range rec.answers() {
					assertNoSecret(t, fmt.Sprintf("the refusal of the provider (%s, answer %d)", tc.mode, i), answer)
				}
				// Exactly one upstream call: the proxy must not repeat a
				// request that already reached the provider.
				upstream := 0
				for _, c := range calls(t)[before:] {
					if strings.HasSuffix(c.Path, "/chat/completions") {
						upstream++
					}
				}
				if upstream != 1 {
					t.Errorf("the double saw %d upstream calls, want exactly 1", upstream)
				}
				attempt.Number = 1
				if err := c.Report(ctx, routed, attempt); err != nil {
					t.Fatalf("report: %v", err)
				}
				reported = append(reported, reportedFailure{requestID: routed.RequestID, class: tc.class, outcome: tc.outcome})
			})
		}
		setMode(t, "ok")
	})

	t.Run("the network boundary holds", func(t *testing.T) {
		// The API answers on the host's loopback.
		if !reachable(t, controllerAddr) {
			t.Fatal("the controller API is not reachable on the host's loopback")
		}
		// The proxy is published on the loopback as well.
		if !reachable(t, proxyAddr) {
			t.Error("the proxy is not reachable on the host's loopback")
		}
		// No other host address may reach the API.
		_, port, err := net.SplitHostPort(controllerAddr)
		if err != nil {
			t.Fatalf("split the controller address %q: %v", controllerAddr, err)
		}
		for _, ip := range hostAddresses(t) {
			if reachable(t, net.JoinHostPort(ip.String(), port)) {
				t.Errorf("the controller API is reachable on %s, it must be loopback only", ip)
			}
		}
		// The proxy is loopback only as well.
		_, proxyPort, err := net.SplitHostPort(proxyAddr)
		if err != nil {
			t.Fatalf("split the proxy address %q: %v", proxyAddr, err)
		}
		for _, ip := range hostAddresses(t) {
			if reachable(t, net.JoinHostPort(ip.String(), proxyPort)) {
				t.Errorf("the proxy is reachable on %s, it must be loopback only", ip)
			}
		}
		// The deployment publishes the two API ports and nothing else: the
		// Prometheus endpoint and the provider double stay inside the
		// deployment. The published ports of the project are the only
		// authority on that: a fixed port on the host would be reached by
		// whatever else runs there, so the check would answer about the
		// machine and not about the deployment.
		// Both API ports have to be published, each of them on the address
		// the run checks: a deployment that publishes them elsewhere, or
		// not at all, would leave the checks above talking to whatever else
		// listens on the host.
		published := map[string]string{}
		for _, p := range publishedPorts(t) {
			if !strings.HasPrefix(p.host, "127.0.0.1:") {
				t.Errorf("the deployment publishes %q, it must be bound to the loopback", p.host)
			}
			switch p.container {
			case "8080", "4000":
				if _, twice := published[p.container]; twice {
					t.Errorf("the deployment publishes the container port %s more than once", p.container)
				}
				published[p.container] = p.host
			default:
				t.Errorf("the deployment publishes %q, only the two API ports may be published", p.host)
			}
		}
		for container, want := range map[string]string{"8080": controllerAddr, "4000": proxyAddr} {
			got, ok := published[container]
			if !ok {
				t.Errorf("the deployment publishes no port for the container port %s", container)
				continue
			}
			if got != want {
				t.Errorf("the container port %s is published on %q, the run checks %q", container, got, want)
			}
		}
		// From the compose network the API answers, the metrics endpoint does
		// not and the provider double inside the controller does not either:
		// the metrics endpoint carries no token, so it stays on the container's
		// own loopback (docs/metrics.md), and the quota surface belongs to
		// the controller's loopback as well.
		out, err := compose(t, "exec", "-T", "litellm", "python3", "-c", networkProbe)
		if err != nil {
			t.Fatalf("the network probe failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "200 0 0") {
			t.Errorf("the network probe returned %q, want the API reachable and neither the metrics endpoint nor the provider double", strings.TrimSpace(out))
		}
	})

	t.Run("the agent lifecycle works from inside the compose network", func(t *testing.T) {
		waitQuotaState(t, "AVAILABLE")
		// The second topology of issue #76: the agent runs in the compose
		// network and reaches the deployment through the internal service
		// addresses. A service name does not resolve on the host, so this
		// client has to live inside the network - and it is the same client
		// the host scenarios use, so both paths run the same contract.
		probe := buildAgentProbe(t)
		out, err := compose(t, "run", "--rm", "--no-deps",
			"-v", probe+":/agent-probe:ro",
			"-e", "E2E_TOKEN="+token,
			"-e", "E2E_PROXY_KEY="+proxyKey,
			"-e", "E2E_PROMPT="+promptMarker,
			"agent")
		if err != nil {
			t.Fatalf("the agent inside the compose network failed: %v\n%s", err, out)
		}
		res := readProbeResult(t, out)
		if res.Alias != alias {
			t.Errorf("the route selected %q, want %q", res.Alias, alias)
		}
		if res.DecisionID == "" || res.RequestID == "" {
			t.Errorf("the route carried no ids: %+v", res)
		}
		if res.Status != http.StatusOK {
			t.Errorf("the proxy answered %d", res.Status)
		}
		if res.Outcome != agent.OutcomeSuccess {
			t.Errorf("the attempt says %q, want %q", res.Outcome, agent.OutcomeSuccess)
		}
		// The decision the agent inside the network took has to be on record:
		// the report reached the controller, not only the proxy.
		if !decisionOnRecord(t, ctx, res.DecisionID) {
			t.Errorf("the decision %q of the agent inside the network is not on record", res.DecisionID)
		}
		// The accounting check below needs the ids of this attempt.
		networkAgent = res
	})

	t.Run("no prompt and no key in the logs", func(t *testing.T) {
		out, err := compose(t, "logs", "--no-color")
		if err != nil {
			t.Fatalf("read the logs: %v\n%s", err, out)
		}
		secrets := forbiddenSecrets
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("the container logs carry %q", secret)
			}
		}
		// The double's own call log holds what it saw of every request, so
		// it has to be clean as well.
		data := callLog(t)
		for _, secret := range secrets {
			if strings.Contains(data, secret) {
				t.Errorf("the call log carries %q", secret)
			}
		}
	})

	t.Run("the accounting holds", func(t *testing.T) {
		// The controller is stopped first, so the database is closed and its
		// write-ahead log is checkpointed before it is read.
		mustCompose(t, "stop", "quota-controller")
		// It is started again whatever the check says: a run that leaves the
		// deployment behind has to leave a deployment that serves, and the
		// next run needs a controller that answers.
		defer restartController(t)
		dir := t.TempDir()
		if out, err := compose(t, "cp", "quota-controller:"+dbPathInContainer, dir); err != nil {
			t.Fatalf("copy the database: %v\n%s", err, out)
		}
		dbPath := findFile(t, dir, "quota-router.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open the database: %v", err)
		}
		defer db.Close()

		rows, err := db.Query(`SELECT request_id, attempt, provider, model, route_source, outcome,
			error_class, decision_id, source, input_tokens, output_tokens, stream_state,
			ttft_ms, latency_ms, task_class FROM usage_records`)
		if err != nil {
			t.Fatalf("read the usage rows: %v", err)
		}
		defer rows.Close()
		type row struct {
			requestID, provider, model, outcome string
			attempt                             int
			// The failure class and the decision are absent on a row that has
			// neither, and the database stores an absent value as NULL. The
			// route source is absent on the row of the proxy's callback: the
			// proxy never sees the routing decision, so it cannot say whether
			// the route came from the controller or was a manual one.
			errorClass, decisionID, routeSource sql.NullString
			// The channel that reported the row.
			source string
			input  sql.NullInt64
			output sql.NullInt64
			// The state of the stream the attempt served. It is absent on a
			// row that had no stream.
			streamState sql.NullString
			// The time to the first token and the duration of the attempt.
			// Both are absent when the boundary did not measure them.
			ttft, latency sql.NullInt64
			// The class of work the request named. It is absent when the
			// request named none.
			taskClass sql.NullString
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.requestID, &r.attempt, &r.provider, &r.model, &r.routeSource,
				&r.outcome, &r.errorClass, &r.decisionID, &r.source, &r.input, &r.output,
				&r.streamState, &r.ttft, &r.latency, &r.taskClass); err != nil {
				t.Fatalf("scan a usage row: %v", err)
			}
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read the usage rows: %v", err)
		}
		if len(all) == 0 {
			t.Fatal("the deployment stored no usage at all")
		}
		byRequest := map[string][]row{}
		for _, r := range all {
			byRequest[r.requestID] = append(byRequest[r.requestID], r)
		}
		// One report, one row: the repeated report added nothing.
		if got := len(byRequest[controllerRouted.RequestID]); got != 1 {
			t.Errorf("the successful request has %d rows, want exactly 1", got)
		}
		for _, r := range byRequest[controllerRouted.RequestID] {
			if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceController {
				t.Errorf("the successful row says route_source %q, want %q", r.routeSource.String, agent.RouteSourceController)
			}
			if r.decisionID.String != controllerRouted.DecisionID {
				t.Errorf("the successful row carries decision %q, want %q", r.decisionID.String, controllerRouted.DecisionID)
			}
			if r.outcome != agent.OutcomeSuccess {
				t.Errorf("the successful row says %q", r.outcome)
			}
			if !r.input.Valid || r.input.Int64 != 11 || !r.output.Valid || r.output.Int64 != 7 {
				t.Errorf("the successful row carries the token counts %v/%v, want 11/7", r.input, r.output)
			}
		}
		// The manual attempt is on record as a manual route without a decision.
		if got := len(byRequest[manualRouted.RequestID]); got != 1 {
			t.Errorf("the manual request has %d rows, want exactly 1", got)
		}
		for _, r := range byRequest[manualRouted.RequestID] {
			if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceManual {
				t.Errorf("the manual row says route_source %q, want %q", r.routeSource.String, agent.RouteSourceManual)
			}
			if r.decisionID.Valid && r.decisionID.String != "" {
				t.Errorf("the manual row carries decision %q, want none", r.decisionID.String)
			}
		}
		// The attempt of the agent inside the compose network is on record as
		// well: a report the controller accepts but does not store would leave
		// the second topology unaccounted.
		if networkAgent.RequestID == "" {
			t.Fatal("the agent inside the compose network reported no request id")
		}
		if got := len(byRequest[networkAgent.RequestID]); got != 1 {
			t.Errorf("the request of the agent inside the compose network has %d rows, want exactly 1", got)
		}
		for _, r := range byRequest[networkAgent.RequestID] {
			if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceController {
				t.Errorf("the row of the agent inside the compose network says route_source %q, want %q", r.routeSource.String, agent.RouteSourceController)
			}
			if r.decisionID.String != networkAgent.DecisionID {
				t.Errorf("the row of the agent inside the compose network carries decision %q, want %q", r.decisionID.String, networkAgent.DecisionID)
			}
			if r.provider != networkAgent.Provider {
				t.Errorf("the row of the agent inside the compose network names provider %q, want %q", r.provider, networkAgent.Provider)
			}
			if r.model != networkAgent.Alias {
				t.Errorf("the row of the agent inside the compose network names model %q, want %q", r.model, networkAgent.Alias)
			}
			if r.outcome != agent.OutcomeSuccess {
				t.Errorf("the row of the agent inside the compose network says %q, want %q", r.outcome, agent.OutcomeSuccess)
			}
		}
		// The row the proxy's callback shim reported is on record as a row of
		// its own: one report, one row, with the counts the provider
		// reported and the decision the request carried.
		callbackRows := byRequest[callbackRequestID]
		if len(callbackRows) != 1 {
			t.Errorf("the request of the proxy callback has %d rows, want exactly 1", len(callbackRows))
		}
		for _, r := range callbackRows {
			if r.source != "litellm.callback" {
				t.Errorf("the row of the proxy callback says source %q, want %q", r.source, "litellm.callback")
			}
			if r.outcome != agent.OutcomeSuccess {
				t.Errorf("the row of the proxy callback says outcome %q, want %q", r.outcome, agent.OutcomeSuccess)
			}
			if r.decisionID.String != callbackDecisionID {
				t.Errorf("the row of the proxy callback carries decision %q, want %q", r.decisionID.String, callbackDecisionID)
			}
			if r.provider != providerName {
				t.Errorf("the row of the proxy callback names provider %q, want %q", r.provider, providerName)
			}
			if r.model != alias {
				t.Errorf("the row of the proxy callback names model %q, want %q", r.model, alias)
			}
			if !r.input.Valid || r.input.Int64 != 11 || !r.output.Valid || r.output.Int64 != 7 {
				t.Errorf("the row of the proxy callback carries the token counts %v/%v, want 11/7", r.input, r.output)
			}
			// A whole answer has no first token: the proxy reports the end of
			// the attempt as its completion time, so a time to the first token
			// here would be the request duration under the wrong name.
			if r.ttft.Valid {
				t.Errorf("the row of the proxy callback carries the time to the first token %v, want none", r.ttft)
			}
			// The class of work the request named is on record: the shim
			// forwards a known one and leaves an unknown one out.
			if !r.taskClass.Valid || r.taskClass.String != "routine" {
				t.Errorf("the row of the proxy callback carries the task class %v, want %q", r.taskClass, "routine")
			}
		}
		// The interrupted stream is on record as a partial stream: the caller
		// got part of the answer, and the row must say that instead of
		// calling it a failure before the first token.
		interruptedRows := byRequest[interruptedRequestID]
		if len(interruptedRows) != 1 {
			t.Errorf("the interrupted stream has %d rows, want exactly 1", len(interruptedRows))
		}
		for _, r := range interruptedRows {
			if r.source != "litellm.callback" {
				t.Errorf("the row of the interrupted stream says source %q, want %q", r.source, "litellm.callback")
			}
			if r.outcome != agent.OutcomePartialStream {
				t.Errorf("the row of the interrupted stream says outcome %q, want %q", r.outcome, agent.OutcomePartialStream)
			}
			if !r.streamState.Valid || r.streamState.String != agent.StreamInterrupted {
				t.Errorf("the row of the interrupted stream says stream_state %q, want %q", r.streamState.String, agent.StreamInterrupted)
			}
			// The connection broke while the proxy read the answer, so the
			// row names the failure it was: a broken network.
			if !r.errorClass.Valid || r.errorClass.String != "network" {
				t.Errorf("the row of the interrupted stream says error_class %q, want %q", r.errorClass.String, "network")
			}
			// The stream delivered a chunk, so the time to its first token
			// was measured - and it is shorter than the attempt itself,
			// which is what tells it apart from a mislabelled duration.
			if !r.ttft.Valid || !r.latency.Valid {
				t.Errorf("the row of the interrupted stream carries the timings %v/%v, want both", r.ttft, r.latency)
			} else if r.ttft.Int64 >= r.latency.Int64 {
				t.Errorf("the row of the interrupted stream says the first token came at %v of an attempt of %v", r.ttft.Int64, r.latency.Int64)
			}
		}
		// The attempt the caller walked away from is on record as a
		// cancellation, and it carries no counts: a cancelled stream has no
		// usage object.
		cancelledRows := byRequest[cancelledRequestID]
		if len(cancelledRows) != 1 {
			t.Errorf("the cancelled attempt has %d rows, want exactly 1", len(cancelledRows))
		}
		for _, r := range cancelledRows {
			if r.source != "litellm.callback" {
				t.Errorf("the row of the cancelled attempt says source %q, want %q", r.source, "litellm.callback")
			}
			if r.outcome != agent.OutcomeCancelled {
				t.Errorf("the row of the cancelled attempt says outcome %q, want %q", r.outcome, agent.OutcomeCancelled)
			}
			if r.input.Valid || r.output.Valid {
				t.Errorf("the row of the cancelled attempt carries the token counts %v/%v, want none", r.input, r.output)
			}
		}
		// A failed attempt is never stored as a success.
		for _, r := range all {
			if r.errorClass.Valid && r.errorClass.String != "" && r.outcome == agent.OutcomeSuccess {
				t.Errorf("the row for %q carries the failure class %q and the outcome %q", r.requestID, r.errorClass.String, r.outcome)
			}
		}
		// Every provider failure is on record with its own class: a failure
		// that was never stored, or stored as another failure, would leave the
		// accounting wrong.
		if len(reported) == 0 {
			t.Fatal("no provider failure was reported")
		}
		for _, f := range reported {
			rows := byRequest[f.requestID]
			if len(rows) != 1 {
				t.Errorf("the failed request %q has %d rows, want exactly 1", f.requestID, len(rows))
				continue
			}
			if !rows[0].errorClass.Valid || rows[0].errorClass.String != f.class {
				t.Errorf("the row for %q carries the failure class %q, want %q", f.requestID, rows[0].errorClass.String, f.class)
			}
			if rows[0].outcome != f.outcome {
				t.Errorf("the row for %q carries the outcome %q, want %q", f.requestID, rows[0].outcome, f.outcome)
			}
		}
		// No duplicate identity, and no prompt anywhere in the stored rows.
		var duplicates int
		if err := db.QueryRow(`SELECT COUNT(*) FROM (
			SELECT request_id, attempt FROM usage_records GROUP BY request_id, attempt HAVING COUNT(*) > 1
		)`).Scan(&duplicates); err != nil {
			t.Fatalf("count duplicates: %v", err)
		}
		if duplicates != 0 {
			t.Errorf("the database holds %d duplicate (request_id, attempt) rows", duplicates)
		}
		for _, r := range all {
			if strings.Contains(r.model, promptMarker) || strings.Contains(r.requestID, promptMarker) {
				t.Errorf("a stored row carries the prompt marker")
			}
		}
	})
}

// probeResult is what the agent probe reports: the alias the route returned,
// the ids that correlate the route, the call and the report, and the class of
// the attempt.
type probeResult struct {
	Alias      string `json:"alias"`
	Provider   string `json:"provider"`
	DecisionID string `json:"decision_id"`
	RequestID  string `json:"request_id"`
	Status     int    `json:"status"`
	Outcome    string `json:"outcome"`
}

// buildAgentProbe compiles the agent that runs inside the compose network. It
// is a static binary, so it runs in the image the agent service uses.
func buildAgentProbe(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "agent-probe")
	cmd := exec.Command("go", "build", "-tags", "e2e", "-o", out, "./deploy/e2e/agentprobe")
	cmd.Dir = filepath.Join(deployDir, "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the agent probe: %v\n%s", err, b)
	}
	return out
}

// readProbeResult reads the probe's own line out of what compose printed: compose
// writes its own lines around the output of the container.
func readProbeResult(t *testing.T, out string) probeResult {
	t.Helper()
	const marker = "AGENT-PROBE "
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, marker) {
			continue
		}
		var res probeResult
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, marker)), &res); err != nil {
			t.Fatalf("decode the probe result: %v", err)
		}
		return res
	}
	t.Fatalf("the probe printed no result:\n%s", out)
	return probeResult{}
}

// newClient is the agent's own client, pointed at the deployed endpoints.
func newClient(withManual bool) *agent.Client {
	c := &agent.Client{
		ControllerURL: controllerURL,
		ProxyURL:      proxyURL,
		Token:         settings.Secret(token),
		ProxyKey:      settings.Secret(proxyKey),
		HTTP:          &http.Client{Timeout: 30 * time.Second},
	}
	if withManual {
		c.Manual = agent.ManualRoute{Alias: alias, Provider: providerName}
	}
	return c
}

// routeRequest is one routing request: task metadata, never content.
func routeRequest(session string) routing.RouteRequest {
	return routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    session,
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskRoutine,
	}
}

// chatBody is the call the agent makes. The prompt marker proves where the
// content went: to the proxy, and nowhere else.
func chatBody() []byte {
	return []byte(`{"model":"ignored-by-the-agent","messages":[{"role":"user","content":"` + promptMarker + `"}]}`)
}

// providerFailure is one provider failure the deployment has to survive: the
// mode the double runs in, and the class and outcome the client has to report
// for it. The classes are what the client derives from the status the proxy
// answers with, so the expectation names the failure and not just a vocabulary.
var providerFailures = []providerFailure{
	// The proxy answers 401 for a refused provider key.
	{mode: "auth", class: agent.ErrorAuth, outcome: agent.OutcomeFailedBeforeFirstToken},
	// The proxy answers 503 for a provider that is not there.
	{mode: "down", class: agent.ErrorProvider, outcome: agent.OutcomeFailedBeforeFirstToken},
	// The proxy answers 429 for a provider that refuses the rate.
	{mode: "rate", class: agent.ErrorRateLimited, outcome: agent.OutcomeFailedBeforeFirstToken},
	// The provider answers 200 and stops short: the proxy cannot complete the
	// answer and reports the failure of the upstream call.
	{mode: "truncated", class: agent.ErrorProvider, outcome: agent.OutcomeFailedBeforeFirstToken},
}

// providerFailure is one entry of providerFailures.
type providerFailure struct {
	mode    string
	class   string
	outcome string
}

// reportedFailure is a provider failure the client reported, with the request
// it belongs to: the accounting has to show the same failure.
type reportedFailure struct {
	requestID string
	class     string
	outcome   string
}

// setMode tells the provider double how to behave next.
//
// The mode file lives in the deployment's own volume, so the test writes it
// through the container that owns it: the file never travels over a
// world-writable directory on the host.
func setMode(t *testing.T, mode string) {
	t.Helper()
	out, err := compose(t, "exec", "-T", "provider-double", "sh", "-c", `printf %s "$1" > /state/mode`, "sh", mode)
	if err != nil {
		t.Fatalf("write the mode file: %v\n%s", err, out)
	}
}

// call is one record of the double's call log. It carries no body: the log
// proves how many calls happened, not what was in them.
type call struct {
	Path      string `json:"path"`
	Mode      string `json:"mode"`
	Model     string `json:"model"`
	BodyBytes int    `json:"body_bytes"`
	Stream    bool   `json:"stream"`
}

// callLog reads the double's call log. The log lives in the deployment's own
// volume, so the test reads it through the container that writes it.
func callLog(t *testing.T) string {
	t.Helper()
	out, err := compose(t, "exec", "-T", "provider-double", "cat", "/state/calls.jsonl")
	if err != nil {
		// An empty log is a valid state: the double writes it on its
		// first request.
		if strings.Contains(out, "No such file") {
			return ""
		}
		t.Fatalf("read the call log: %v\n%s", err, out)
	}
	return out
}

// calls reads the double's call log.
func calls(t *testing.T) []call {
	t.Helper()
	data := callLog(t)
	var out []call
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var c call
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("decode a call record: %v", err)
		}
		out = append(out, c)
	}
	return out
}

// quotaStatus is the provider's view as the status endpoint reports it: the
// actionable quota state and the provider health behind it.
type quotaStatus struct {
	state         string
	unknownReason string
	healthState   string
	healthReason  string
}

// matches reports whether the observed status carries everything the scenario
// waits for. An empty field in the expectation is not checked.
func (s quotaStatus) matches(want quotaStatus) bool {
	return s.state == want.state &&
		(want.unknownReason == "" || s.unknownReason == want.unknownReason) &&
		(want.healthState == "" || s.healthState == want.healthState) &&
		(want.healthReason == "" || s.healthReason == want.healthReason)
}

// waitQuota waits until the controller reports the given quota state and
// provider health. The controller polls the double every couple of seconds, so
// a scenario waits for the observation instead of assuming it.
//
// The wait has a deadline, and so has every request it makes: a controller
// that stalls must fail this scenario and not hold the run until the global
// test timeout.
func waitQuota(t *testing.T, want quotaStatus) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	last := quotaStatus{}
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		last = readQuotaStatus(t, ctx)
		cancel()
		if last.matches(want) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("the controller did not report the quota %+v (last %+v)", want, last)
}

// waitQuotaState waits until the controller reports the given quota state.
func waitQuotaState(t *testing.T, state string) {
	t.Helper()
	waitQuota(t, quotaStatus{state: state})
}

// readQuotaStatus reads the provider's quota and health state from the status
// endpoint.
func readQuotaStatus(t *testing.T, ctx context.Context) quotaStatus {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, controllerURL+"/v1/status", nil)
	if err != nil {
		return quotaStatus{}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		return quotaStatus{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return quotaStatus{}
	}
	var out struct {
		Providers []struct {
			Provider string `json:"provider"`
			Quota    *struct {
				State         string `json:"state"`
				UnknownReason string `json:"unknown_reason"`
			} `json:"quota"`
			Health *struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"health"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return quotaStatus{}
	}
	for _, p := range out.Providers {
		if p.Provider != providerName {
			continue
		}
		status := quotaStatus{}
		if p.Quota != nil {
			status.state = p.Quota.State
			status.unknownReason = p.Quota.UnknownReason
		}
		if p.Health != nil {
			status.healthState = p.Health.State
			status.healthReason = p.Health.Reason
		}
		return status
	}
	return quotaStatus{}
}

// waitUsageRow waits until the controller holds a usage row for the request.
//
// The proxy's callback shim posts its report in the background, so the row
// appears a moment after the call. The database is copied out of the
// container, which keeps writing while it runs: a copy that was caught
// mid-write is not readable, and is simply tried again.
func waitUsageRow(t *testing.T, requestID string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		dir := t.TempDir()
		if out, err := compose(t, "cp", "quota-controller:"+dbPathInContainer, dir); err != nil {
			t.Fatalf("copy the database: %v\n%s", err, out)
		}
		dbPath := findFile(t, dir, "quota-router.db")
		db, err := sql.Open("sqlite", dbPath)
		if err == nil {
			var n int
			err = db.QueryRow(`SELECT COUNT(*) FROM usage_records WHERE request_id = ?`, requestID).Scan(&n)
			db.Close()
			if err == nil && n > 0 {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the controller stored no usage row for %q", requestID)
}

// decisionOnRecord reports whether the controller still holds the decision.
//
// The request carries a deadline: a controller that stalls must fail the
// scenario and not hold the run until the global test timeout.
func decisionOnRecord(t *testing.T, ctx context.Context, id string) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, controllerURL+"/v1/routing/decisions", nil)
	if err != nil {
		t.Fatalf("read the decisions: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		t.Fatalf("read the decisions: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Decisions []struct {
			DecisionID string `json:"decision_id"`
		} `json:"decisions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode the decisions: %v", err)
	}
	for _, d := range out.Decisions {
		if d.DecisionID == id {
			return true
		}
	}
	return false
}

// waitController waits until the controller answers (or stops answering) on the
// host's loopback.
// waitController waits until the controller answers or stops answering.
func waitController(t *testing.T, up bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		answering := reachable(t, controllerAddr)
		if answering == up {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("the controller did not come %s in time", map[bool]string{true: "up", false: "down"}[up])
}

// restartController starts the stopped controller again and waits until it
// answers.
//
// It reports the failure instead of failing the test: it runs after the
// assertions of the accounting check, and a test that already failed must not
// be turned into a panic by a second failure in a deferred call.
func restartController(t *testing.T) {
	t.Helper()
	if out, err := compose(t, "start", "quota-controller"); err != nil {
		t.Errorf("start the controller again: %v\n%s", err, out)
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if reachable(t, controllerAddr) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Error("the controller did not come up again in time")
}

// proxyServes reports whether the proxy still answers a model call.
//
// The request carries a deadline: a proxy that stalls must fail the scenario
// and not hold the run until the global test timeout.
func proxyServes(t *testing.T, ctx context.Context) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions", strings.NewReader(`{"model":"`+alias+`","messages":[]}`))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+proxyKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// reachable reports whether a TCP connection to the address succeeds.
func reachable(t *testing.T, address string) bool {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// publisher is one published port as Compose prints it:
// "8080/tcp -> 127.0.0.1:18080".
type publisher struct {
	// container is the port inside the container, "8080".
	container string
	// host is the host side of the binding, "127.0.0.1:18080". It is empty
	// when the container only exposes the port without publishing it.
	host string
}

// publisherPattern matches one published mapping in the Publishers column of
// `docker compose ps`: the container port with its protocol, an arrow and the
// host side of the binding. A container with two mappings of the same port
// prints two of them, and the column is not comma separated.
var publisherPattern = regexp.MustCompile(`(\d+)/\S+ -> (\S+)`)

// publishedPorts lists the host ports the running deployment publishes.
func publishedPorts(t *testing.T) []publisher {
	t.Helper()
	out, err := compose(t, "ps", "--format", "{{.Publishers}}")
	if err != nil {
		t.Fatalf("read the published ports: %v\n%s", err, out)
	}
	var all []publisher
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.NewReplacer("[", "", "]", "").Replace(line))
		if line == "" {
			continue
		}
		matches := publisherPattern.FindAllStringSubmatch(line, -1)
		if len(matches) == 0 {
			t.Fatalf("unreadable publisher %q", line)
		}
		for _, m := range matches {
			container, host := m[1], m[2]
			// A container that exposes a port without publishing it has no
			// host side: ":0" is the empty binding Compose prints.
			if host == "" || strings.HasSuffix(host, ":0") {
				continue
			}
			all = append(all, publisher{container: container, host: host})
		}
	}
	return all
}

// hostAddresses lists the host's addresses a published port must not answer
// on: everything but the loopback. The link-local addresses are left out, they
// need a scope to be dialed and say nothing about the publication.
func hostAddresses(t *testing.T) []net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("read the host addresses: %v", err)
	}
	var out []net.IP
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, ipnet.IP)
	}
	return out
}

// networkProbe runs inside the proxy container: it reports the status of the
// controller's API, of its Prometheus endpoint and of the provider double that
// runs inside the controller's own container. The last one must not answer:
// the quota surface belongs to the controller's loopback, not to the network.
const networkProbe = `
import urllib.request, urllib.error
def code(url):
    try:
        with urllib.request.urlopen(url, timeout=5) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return 0
print(code("http://quota-controller:8080/health"), code("http://quota-controller:9100/metrics"), code("http://quota-controller:8081/health"))
`

// compose runs a compose command against the smoke deployment.
func compose(t *testing.T, args ...string) (string, error) {
	t.Helper()
	full := []string{"compose", "-p", project, "-f", baseFile, "-f", overrideFile}
	cmd := exec.Command("docker", append(full, args...)...)
	cmd.Dir = deployDir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mustCompose runs a compose command and fails the test when it does not work.
func mustCompose(t *testing.T, args ...string) {
	t.Helper()
	out, err := compose(t, args...)
	if err != nil {
		t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// findFile looks for a file by name below a directory.
func findFile(t *testing.T, dir, name string) string {
	t.Helper()
	var found string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && info.Name() == name {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("search for %s: %v", name, err)
	}
	if found == "" {
		t.Fatalf("no %s below %s", name, dir)
	}
	return found
}

// recorder stands in front of the controller and records the request bodies it
// forwards, so the test can prove what the controller was asked.
type recorder struct {
	mu        sync.Mutex
	records   [][]byte
	responses [][]byte
	server    *httptest.Server
}

func newRecorder(t *testing.T, target string) *recorder {
	t.Helper()
	r := &recorder{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, "read the request", http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.records = append(r.records, body)
		r.mu.Unlock()
		out, err := http.NewRequestWithContext(req.Context(), req.Method, target+req.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build the request", http.StatusInternalServerError)
			return
		}
		for name, values := range req.Header {
			for _, v := range values {
				out.Header.Add(name, v)
			}
		}
		resp, err := smokeHTTP.Do(out)
		if err != nil {
			http.Error(w, "forward the request", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		if err != nil {
			http.Error(w, "read the answer", http.StatusBadGateway)
			return
		}
		r.mu.Lock()
		r.responses = append(r.responses, answer)
		r.mu.Unlock()
		for name, values := range resp.Header {
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(answer)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *recorder) bodies() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.records...)
}

// answers returns the bodies the proxy answered with.
func (r *recorder) answers() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.responses...)
}
