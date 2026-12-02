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

// scenarioSecretHeaderStaysAtTheProxy proves that the credential a client
// uses to say "I report this attempt myself" never reaches the provider.
//
// The header carries the deployment's secret. The proxy reads it and stays
// silent, and the provider must never see it: a provider that received the
// deployment's secret would hold a credential it was never given, and the
// proxy's silence would be the only thing standing between the two. LiteLLM
// forwards no client header by default, and the deployment's configuration
// does not turn that on - this scenario is the check that the pinned proxy
// image really behaves that way.
func scenarioSecretHeaderStaysAtTheProxy(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	before := len(run.calls(t))

	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, alias, promptMarker)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, run.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the proxy request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+run.cfg.proxyKey)
	req.Header.Set("Content-Type", "application/json")
	// The header the deployment trusts: the proxy must read it, and the
	// provider must never see it.
	req.Header.Set("X-Quota-Router-Self-Reported", run.cfg.selfReportedSecret)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		t.Fatalf("call the proxy: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the proxy answered %d", resp.StatusCode)
	}

	calls := run.calls(t)
	if len(calls) <= before {
		t.Fatalf("the provider saw no call: %d calls", len(calls))
	}
	for _, c := range calls[before:] {
		if c.QuotaRouterHeader {
			t.Fatalf("a header of the deployment's own naming reached the provider")
		}
	}
	// The secret itself is not in the call log either: the log holds no
	// header value at all, and a secret that reached a file would be as bad
	// as one that reached the provider.
	log := run.callLog(t)
	if strings.Contains(log, run.cfg.selfReportedSecret) {
		t.Fatalf("the secret is in the call log")
	}
}
