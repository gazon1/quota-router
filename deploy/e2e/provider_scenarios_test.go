//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gazon1/quota-router/internal/agent"
)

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

// scenarioCallLogSafety proves that the provider double writes down no field
// of a request it does not expect.
func scenarioCallLogSafety(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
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
	before := len(run.calls(t))
	out, err := run.compose(t, "exec", "-T", "provider-double", "python3", "-c", script)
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
	data := run.callLog(t)
	if strings.Contains(data, promptMarker) {
		t.Errorf("the call log carries %q", promptMarker)
	}
	// The records have to be there: a log that holds nothing proves
	// nothing about the fields it left out.
	newCalls := run.calls(t)[before:]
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
}

// scenarioUnusableQuota proves that an unusable quota does not route, and
// that the manual fallback does not replace the policy answer.
func scenarioUnusableQuota(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// The client carries a manual route, so this also proves that a policy
	// answer is never replaced by the manual fallback.
	c := run.newClient(true)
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
		run.setMode(t, tc.mode)
		// The quota state alone cannot tell the two failure modes apart:
		// an unusable quota and a stale observation both read as
		// UNKNOWN, because neither observation is usable. The provider
		// health does tell them apart, and its reason only changes
		// after a poll in the new mode, so waiting for it proves the
		// mode was really exercised.
		run.waitQuota(t, tc.want)
		if _, err := c.Route(ctx, routeRequest("e2e-session-"+tc.mode)); !errors.Is(err, agent.ErrNoRoute) {
			t.Fatalf("%s: the route must not be granted, got %v", tc.why, err)
		}
	}
	run.setMode(t, "ok")
	run.waitQuotaState(t, "AVAILABLE")
}

// scenarioProviderFailure proves that a provider failure is bounded and is
// not retried blindly.
func scenarioProviderFailure(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	for _, tc := range providerFailures {
		t.Run(tc.mode, func(t *testing.T) {
			run.setMode(t, tc.mode)
			before := len(run.calls(t))
			// The proxy traffic goes through a recorder, so the payload of
			// the provider's refusal is visible: an upstream error must
			// not carry the prompt or a credential back to the caller.
			rec := newRecorder(t, run.cfg.proxyURL)
			c := run.newClient(false)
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
			for _, c := range run.calls(t)[before:] {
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
			run.ev.reported = append(run.ev.reported, reportedFailure{requestID: routed.RequestID, class: tc.class, outcome: tc.outcome})
		})
	}
	run.setMode(t, "ok")
}

// scenarioProxyCallbackReport proves that the proxy's callback shim reports
// the attempt it served.
func scenarioProxyCallbackReport(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// A request that carries its identity in the metadata is reported by
	// the proxy's callback shim (issue #69): the shim posts one report
	// per terminal event, and the controller stores it as a row of its
	// own. The agent's own channel is a different one, so this request
	// is a request of its own and not a second report of the agent's.
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],`+
		`"metadata":{"request_id":%q,"attempt":1,"decision_id":%q,"provider":%q,"task_class":"routine"}}`,
		alias, promptMarker, callbackRequestID, callbackDecisionID, providerName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, run.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+run.cfg.proxyKey)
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
	run.waitUsageRow(t, callbackRequestID)
}

// scenarioInterruptedStream proves that a stream that broke after a chunk is
// reported as a partial stream.
func scenarioInterruptedStream(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// The provider's stream breaks after it delivered a chunk. The caller
	// got part of the answer, so the row has to say that: the attempt
	// neither succeeded nor failed before its first token.
	run.setMode(t, "streamcut")
	defer run.setMode(t, "ok")
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true,`+
		`"metadata":{"request_id":%q,"attempt":1,"provider":%q}}`,
		alias, promptMarker, interruptedRequestID, providerName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, run.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+run.cfg.proxyKey)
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
	run.waitUsageRow(t, interruptedRequestID)
}

// scenarioCancelledStream proves that an attempt the caller walked away from
// is reported as a cancellation.
func scenarioCancelledStream(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// The caller stops reading and closes the connection in the middle of
	// the stream. The provider did not fail: the caller went away, so
	// the row has to say that and not count a success.
	run.setMode(t, "stream")
	defer run.setMode(t, "ok")
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true,`+
		`"metadata":{"request_id":%q,"attempt":1,"provider":%q}}`,
		alias, promptMarker, cancelledRequestID, providerName)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, run.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+run.cfg.proxyKey)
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
	run.waitUsageRow(t, cancelledRequestID)
}

// setMode tells the provider double how to behave next.
//
// The mode file lives in the deployment's own volume, so the test writes it
// through the container that owns it: the file never travels over a
// world-writable directory on the host.
func (r *smokeRun) setMode(t *testing.T, mode string) {
	t.Helper()
	out, err := r.compose(t, "exec", "-T", "provider-double", "sh", "-c", `printf %s "$1" > /state/mode`, "sh", mode)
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
func (r *smokeRun) callLog(t *testing.T) string {
	t.Helper()
	out, err := r.compose(t, "exec", "-T", "provider-double", "cat", "/state/calls.jsonl")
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
func (r *smokeRun) calls(t *testing.T) []call {
	t.Helper()
	data := r.callLog(t)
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
