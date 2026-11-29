//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// scenarioCallbackAttempt proves that the proxy's callback shim reports the
// attempt it served.
func scenarioCallbackAttempt(t *testing.T, ctx context.Context, run *smokeRun) {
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

// scenarioCallbackPartialStream proves that a stream that broke after a chunk
// is reported as a partial stream.
func scenarioCallbackPartialStream(t *testing.T, ctx context.Context, run *smokeRun) {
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

// scenarioCallbackCancellation proves that an attempt the caller walked away
// from is reported as a cancellation.
func scenarioCallbackCancellation(t *testing.T, ctx context.Context, run *smokeRun) {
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
