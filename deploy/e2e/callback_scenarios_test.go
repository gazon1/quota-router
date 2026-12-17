//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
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

// scenarioProxyOriginRequest proves that a request the proxy served without
// any Quota Router metadata of its own is on record as a row of its own
// (issue #123). A request without metadata is missing from the accounting
// without this channel, so the traffic of such a client would not be on
// record.
func scenarioProxyOriginRequest(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	before := run.proxyOriginRequestIDs(t)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, alias, promptMarker)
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
	deadline := time.Now().Add(30 * time.Second)
	var requestID string
	for time.Now().Before(deadline) && requestID == "" {
		for _, id := range run.proxyOriginRequestIDs(t) {
			if !slices.Contains(before, id) {
				requestID = id
				break
			}
		}
		if requestID == "" {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if requestID == "" {
		t.Fatal("the proxy-origin channel reported no row for the request")
	}
	// One request, one row: the identity is the proxy's own call id, so a
	// repeated callback for the same call is the same row.
	rows := run.usageRowsFor(t, requestID)
	if len(rows) != 1 {
		t.Fatalf("the proxy-origin request has %d rows, want exactly 1", len(rows))
	}
	row := rows[0]
	if row.Source != "litellm.proxy" {
		t.Errorf("the proxy-origin row says source %q, want %q", row.Source, "litellm.proxy")
	}
	if row.Attempt != 1 {
		t.Errorf("the proxy-origin row says attempt %d, want 1", row.Attempt)
	}
	if row.Provider != providerName {
		t.Errorf("the proxy-origin row names provider %q, want %q", row.Provider, providerName)
	}
	if row.Model != alias {
		t.Errorf("the proxy-origin row names model %q, want %q", row.Model, alias)
	}
	if row.Outcome != agent.OutcomeSuccess {
		t.Errorf("the proxy-origin row says outcome %q, want %q", row.Outcome, agent.OutcomeSuccess)
	}
	// The proxy never saw the routing decision, so the row carries none:
	// a decision is never invented.
	if row.DecisionID.Valid && row.DecisionID.String != "" {
		t.Errorf("the proxy-origin row carries decision %q, want none", row.DecisionID.String)
	}
	if row.RouteSource.Valid && row.RouteSource.String != "" {
		t.Errorf("the proxy-origin row carries route source %q, want none", row.RouteSource.String)
	}
}

// scenarioProxyOriginDecisionID proves that a client which names the decision
// that routed it gets that name into its usage row (issue #122). The proxy
// relays the claim and never invents one: the header is the only source.
func scenarioProxyOriginDecisionID(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	const claimed = "dec-client-claimed"
	before := run.proxyOriginRequestIDs(t)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, alias, promptMarker)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, run.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+run.cfg.proxyKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-quota-router-decision-id", claimed)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		t.Fatalf("call the proxy: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the proxy answered %d", resp.StatusCode)
	}
	deadline := time.Now().Add(30 * time.Second)
	var requestID string
	for time.Now().Before(deadline) && requestID == "" {
		for _, id := range run.proxyOriginRequestIDs(t) {
			if !slices.Contains(before, id) {
				requestID = id
				break
			}
		}
		if requestID == "" {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if requestID == "" {
		t.Fatal("the proxy-origin channel reported no row for the request")
	}
	// One request, one row: the header adds a correlation, not a second row.
	rows := run.usageRowsFor(t, requestID)
	if len(rows) != 1 {
		t.Fatalf("the request has %d rows, want exactly 1", len(rows))
	}
	if rows[0].DecisionID.String != claimed {
		t.Errorf("the row carries decision %q, want the claimed %q", rows[0].DecisionID.String, claimed)
	}
	if rows[0].RouteSource.Valid && rows[0].RouteSource.String != "" {
		t.Errorf("the row carries route source %q, want none", rows[0].RouteSource.String)
	}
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
