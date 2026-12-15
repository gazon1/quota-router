package quota_decision

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestParseDeployment(t *testing.T) {
	provider, model, err := parseDeployment("commandcode-account-a/stealth/glyph-cluster:free")
	if err != nil || provider != "commandcode-account-a" || model != "stealth/glyph-cluster:free" {
		t.Fatalf("parseDeployment() = %q, %q, %v", provider, model, err)
	}
	for _, bad := range []string{"", "__no_route__", "commandcode-account-a/", "/model", "model"} {
		if _, _, err := parseDeployment(bad); err == nil {
			t.Errorf("parseDeployment(%q) accepted an invalid deployment", bad)
		}
	}
}

func TestFetchDecisionValidation(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name    string
		status  int
		doc     decisionDoc
		wantErr bool
	}{
		{"valid", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, false},
		{"unknown", http.StatusNotFound, decisionDoc{}, true},
		{"expired", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now.Add(-time.Hour), MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"mismatch", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-other", SessionID: "sess-a"}, true},
		{"no route", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "__no_route__", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"zero version", http.StatusOK, decisionDoc{ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"negative version", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: -1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"published version", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 42, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, false},
		{"version above the supported range", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: maxDecisionVersion + 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"missing document version", http.StatusOK, decisionDoc{Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"unknown document version", http.StatusOK, decisionDoc{DocumentVersion: supportedDecisionDocumentVersion + 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"ttl overflow", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: int(math.MaxInt64 / int64(time.Second)), ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"future", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now.Add(time.Minute), MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"one second ahead", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now.Add(time.Second), MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"huge ttl", http.StatusOK, decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: int((maxDecisionTTL + time.Hour).Seconds()), ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_ = json.NewEncoder(w).Encode(tc.doc)
				}
			}))
			defer srv.Close()
			p := &Plugin{
				cfg:    Config{ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"}, DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
				client: srv.Client(),
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, err := p.fetch(ctx, "dec-a", "sess-a")
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetch() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// A decision stamped in the future is refused without a skew allowance. The
// boundary is checked exactly, so the rule is not "a future timestamp is
// probably fine".
func TestFetchRejectsAnyFutureTimestamp(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name     string
		observed time.Time
		wantErr  bool
	}{
		{"exactly now", now, false},
		{"one nanosecond ahead", now.Add(time.Nanosecond), true},
		{"one nanosecond behind", now.Add(-time.Nanosecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(decisionDoc{
					DocumentVersion: 1, Version: 1, ObservedAt: tc.observed, MaxAgeSeconds: 60,
					ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a",
				})
			}))
			defer srv.Close()
			p := &Plugin{
				cfg:    Config{ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"}, DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
				client: srv.Client(),
				clock:  func() time.Time { return now },
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, err := p.fetch(ctx, "dec-a", "sess-a")
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetch() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestInitRequiresControllerURL(t *testing.T) {
	if _, err := Init(map[string]any{"controller_url": "", "provider_instances": []any{"x"}, "allow_unauthenticated_controller": true}); err == nil {
		t.Fatal("Init accepted an empty controller_url")
	}
}

// An empty list of instances is a deployment that manages no provider: every
// decision is refused and the gateway serves nothing. It is a state an
// operator can reach on purpose, so the plugin starts.
func TestInitAcceptsADeploymentWithoutAManagedInstance(t *testing.T) {
	plugin, err := Init(withDurableUsage(t, map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{},
		"allow_unauthenticated_controller": true,
	}))
	if err != nil {
		t.Fatalf("Init rejected a deployment without a managed instance: %v", err)
	}
	if got := plugin.(*Plugin).cfg.ProviderInstances; len(got) != 0 {
		t.Fatalf("provider instances = %v, want none", got)
	}
	_ = plugin.Cleanup()
}

func withDurableUsage(t *testing.T, cfg map[string]any) map[string]any {
	t.Helper()
	cfg["usage_url"] = "http://127.0.0.1:1/v1/usage"
	cfg["usage_outbox_path"] = t.TempDir()
	cfg["allow_unauthenticated_usage"] = true
	return cfg
}

func TestInitRequiresDurableUsagePathAndURL(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true,
		}
	}
	if _, err := Init(base()); err == nil {
		t.Fatal("Init accepted a configuration without usage_outbox_path")
	}
	cfg := base()
	cfg["usage_outbox_path"] = t.TempDir()
	cfg["allow_unauthenticated_usage"] = true
	if _, err := Init(cfg); err == nil {
		t.Fatal("Init accepted a configuration without usage_url")
	}
}

func TestInitRequiresPositiveOutboxBounds(t *testing.T) {
	base := func() map[string]any {
		return withDurableUsage(t, map[string]any{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true,
		})
	}

	omitted := base()
	plugin, err := Init(omitted)
	if err != nil {
		t.Fatalf("Init rejected omitted bounds: %v", err)
	}
	if got := plugin.(*Plugin).cfg; got.UsageOutboxMaxEvents != defaultOutboxMaxEvents || got.UsageOutboxMaxBytes != defaultOutboxMaxBytes {
		t.Fatalf("omitted bounds = %d/%d, want defaults %d/%d", got.UsageOutboxMaxEvents, got.UsageOutboxMaxBytes, defaultOutboxMaxEvents, defaultOutboxMaxBytes)
	}
	_ = plugin.Cleanup()

	for _, testCase := range []struct {
		name   string
		events any
		bytes  any
	}{
		{name: "zero events", events: 0},
		{name: "zero bytes", bytes: 0},
		{name: "negative events", events: -1},
		{name: "negative bytes", bytes: -1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := base()
			if testCase.events != nil {
				cfg["usage_outbox_max_events"] = testCase.events
			}
			if testCase.bytes != nil {
				cfg["usage_outbox_max_bytes"] = testCase.bytes
			}
			if _, err := Init(cfg); err == nil {
				t.Fatalf("Init accepted %s", testCase.name)
			}
		})
	}

	cfg := base()
	cfg["usage_outbox_max_events"] = 7
	cfg["usage_outbox_max_bytes"] = 4096
	plugin, err = Init(cfg)
	if err != nil {
		t.Fatalf("Init rejected positive bounds: %v", err)
	}
	got := plugin.(*Plugin).cfg
	if got.UsageOutboxMaxEvents != 7 || got.UsageOutboxMaxBytes != 4096 {
		t.Fatalf("positive bounds = %d/%d, want 7/4096", got.UsageOutboxMaxEvents, got.UsageOutboxMaxBytes)
	}
	_ = plugin.Cleanup()
}

func TestInitFailsWhenTheInitialStatusCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, statusName), 0o700); err != nil {
		t.Fatalf("create status directory: %v", err)
	}
	_, err := Init(map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
		"allow_unauthenticated_controller": true,
		"usage_url":                        "http://127.0.0.1:1/v1/usage", "allow_unauthenticated_usage": true,
		"usage_outbox_path": dir,
	})
	if err == nil {
		t.Fatal("Init started although the initial outbox status could not be written")
	}
}

func TestInitEnvSecrets(t *testing.T) {
	t.Setenv("MISSING_TOKEN", "")
	_, err := Init(map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"}, "controller_token": "env.MISSING_TOKEN",
	})
	if err == nil {
		t.Fatal("Init accepted an empty controller env token")
	}
	t.Setenv("MISSING_TOKEN", "token")
	if _, err := Init(withDurableUsage(t, map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"}, "controller_token": "env.MISSING_TOKEN",
	})); err != nil {
		t.Fatalf("Init rejected a set controller env token: %v", err)
	}
	if _, err := Init(map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"}, "allow_unauthenticated_controller": true,
		"usage_url": "http://127.0.0.1:1/v1/usage", "usage_token": "env.MISSING_TOKEN2",
	}); err == nil {
		t.Fatal("Init accepted an empty usage env token")
	}
	if _, err := Init(withDurableUsage(t, map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"}, "allow_unauthenticated_controller": true,
		"usage_url": "http://127.0.0.1:1/v1/usage", "allow_unauthenticated_usage": true,
	})); err != nil {
		t.Fatalf("Init rejected explicit unauthenticated usage mode: %v", err)
	}
}

// The timeout of the plugin is a bound, not a wish. A value that is not a
// finite number, or one that is larger than the bound, is a configuration
// error: it is not silently repaired.
func TestInitRejectsAnUnboundedTimeout(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true,
		}
	}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"not a number", math.NaN()},
		{"infinity", math.Inf(1)},
		{"negative infinity", math.Inf(-1)},
		{"above the bound", maxTimeout.Seconds() + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			cfg["timeout_seconds"] = tc.value
			if _, err := Init(cfg); err == nil {
				t.Fatalf("Init accepted the timeout %v", tc.value)
			}
		})
	}
	cfg := withDurableUsage(t, base())
	cfg["timeout_seconds"] = 60.0
	plugin, err := Init(cfg)
	if err != nil {
		t.Fatalf("Init rejected a bounded timeout: %v", err)
	}
	if got := plugin.(*Plugin).cfg.TimeoutSeconds; got != 60 {
		t.Fatalf("timeout = %v, want 60", got)
	}
}

// A timeout that rounds down to a zero duration is refused: a client without
// a timeout waits for the peer forever, which is the opposite of the bound
// the configuration asked for.
func TestInitRejectsATimeoutThatRoundsToZero(t *testing.T) {
	for _, value := range []float64{1e-12, 1e-10, 0.5e-9} {
		_, err := Init(map[string]any{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true, "timeout_seconds": value,
		})
		if err == nil {
			t.Fatalf("Init accepted the timeout %v", value)
		}
	}
}

// Every plugin that starts has a client with a real timeout.
func TestInitAlwaysBuildsAClientWithAPositiveTimeout(t *testing.T) {
	cases := []map[string]any{
		{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true,
		},
		{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true, "timeout_seconds": 1.0,
		},
		{
			"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
			"allow_unauthenticated_controller": true, "timeout_seconds": 0.001,
		},
	}
	for _, cfg := range cases {
		withDurableUsage(t, cfg)
		plugin, err := Init(cfg)
		if err != nil {
			t.Fatalf("Init rejected a valid timeout: %v", err)
		}
		if timeout := plugin.(*Plugin).client.Timeout; timeout <= 0 {
			t.Fatalf("the client timeout is %v, want a positive bound", timeout)
		}
	}
}

// A secret that the environment holds as blanks is an empty secret: it is
// refused like a missing one. A secret that the environment holds is resolved
// to its value, for the controller and for the usage endpoint alike.
func TestInitResolvesTheSecretsOfTheEnvironment(t *testing.T) {
	t.Setenv("QUOTA_TOKEN", "   ")
	if _, err := Init(map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"}, "controller_token": "env.QUOTA_TOKEN",
	}); err == nil {
		t.Fatal("Init accepted a blank controller env token")
	}
	t.Setenv("QUOTA_TOKEN", "secret")
	t.Setenv("QUOTA_USAGE_TOKEN", "usage-secret")
	plugin, err := Init(withDurableUsage(t, map[string]any{
		"controller_url": "http://127.0.0.1:1", "provider_instances": []any{"stub-account-a"},
		"controller_token": "env.QUOTA_TOKEN", "usage_url": "http://127.0.0.1:1/v1/usage", "usage_token": "env.QUOTA_USAGE_TOKEN",
	}))
	if err != nil {
		t.Fatalf("Init rejected the environment secrets: %v", err)
	}
	p := plugin.(*Plugin)
	if p.cfg.ControllerToken != "secret" {
		t.Fatalf("controller token = %q, want the value of the environment", p.cfg.ControllerToken)
	}
	if p.cfg.UsageToken != "usage-secret" {
		t.Fatalf("usage token = %q, want the value of the environment", p.cfg.UsageToken)
	}
}

func TestPreRequestHookReadsConfiguredHeaders(t *testing.T) {
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if strings.HasSuffix(r.URL.Path, "/admit") {
				_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
				return
			}
			answerConsumption(w, r, "stub-account-a/anything")
			return
		}
		if r.URL.Query().Get("session_id") != "sess-a" {
			t.Errorf("session query = %q", r.URL.Query().Get("session_id"))
		}
		_ = json.NewEncoder(w).Encode(decisionDoc{
			DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything",
			DecisionID: "dec-a", SessionID: "sess-a",
		})
	}))
	defer srv.Close()
	p := &Plugin{
		cfg:    Config{ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"}, DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
		client: srv.Client(),
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a"})
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := p.PreRequestHook(ctx, req); err != nil {
		t.Fatal(err)
	}
	provider, model, _ := req.GetRequestFields()
	if provider != "stub-account-a" || model != "anything" {
		t.Fatalf("request = %q/%q, want stub-account-a/anything", provider, model)
	}
}

func TestDispatchIdentityHeadersUseTheTrustedRequest(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
		"x-quota-request-id": {"spoofed-request"},
		"X-Quota-Attempt":    {"99"},
		"x-other":            {"kept"},
	})
	setDispatchIdentityHeaders(ctx, "request-1", 1)
	headers, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if got := headers[requestIDHeader]; len(got) != 1 || got[0] != "request-1" {
		t.Fatalf("request identity = %v, want the trusted request", got)
	}
	if got := headers[attemptHeader]; len(got) != 1 || got[0] != "1" {
		t.Fatalf("attempt identity = %v, want 1", got)
	}
	if got := headers["x-other"]; len(got) != 1 || got[0] != "kept" {
		t.Fatalf("unrelated extra header = %v, want it kept", got)
	}
}

func TestDispatchIdentityKeepsTheRequestAcrossAttempts(t *testing.T) {
	first := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first.SetValue(schemas.BifrostContextKeyNumberOfRetries, 0)
	second := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	second.SetValue(schemas.BifrostContextKeyNumberOfRetries, 1)

	setDispatchIdentityHeaders(first, "request-1", attempt(first))
	setDispatchIdentityHeaders(second, "request-1", attempt(second))
	firstHeaders, _ := first.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	secondHeaders, _ := second.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if firstHeaders[requestIDHeader][0] != secondHeaders[requestIDHeader][0] {
		t.Fatalf("the attempts changed the request identity: %v and %v",
			firstHeaders[requestIDHeader], secondHeaders[requestIDHeader])
	}
	if firstHeaders[attemptHeader][0] != "1" || secondHeaders[attemptHeader][0] != "2" {
		t.Fatalf("attempt identities = %v and %v, want 1 and 2",
			firstHeaders[attemptHeader], secondHeaders[attemptHeader])
	}
}

func TestAdmissionCarriesTheDispatchIdentity(t *testing.T) {
	seen := make(chan [2]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- [2]string{r.Header.Get(requestIDHeader), r.Header.Get(attemptHeader)}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"admitted":true,"reason":"","reset_at":""}`))
	}))
	defer server.Close()
	plugin := &Plugin{cfg: Config{ControllerURL: server.URL}, client: server.Client()}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if err := plugin.admit(ctx, "dec-a", "sess-a", "attempt-a", "request-a", 1); err != nil {
		t.Fatalf("admit: %v", err)
	}
	got := <-seen
	if got != [2]string{"request-a", "1"} {
		t.Fatalf("admission identity = %v, want request-a/1", got)
	}
}

// The decision document is checked field by field: an empty deployment and a
// session that does not belong to the decision are refused on their own.
func TestFetchRejectsAnEmptyDeploymentAndAForeignSession(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name string
		doc  decisionDoc
	}{
		{"empty deployment", decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "", DecisionID: "dec-a", SessionID: "sess-a"}},
		{"foreign session", decisionDoc{DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(tc.doc)
			}))
			defer srv.Close()
			p := &Plugin{
				cfg:    Config{ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"}, DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
				client: srv.Client(),
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if _, err := p.fetch(ctx, "dec-a", "sess-a"); err == nil {
				t.Fatalf("fetch() accepted %s", tc.name)
			}
		})
	}
}

// The request is bound to the Go decision and to nothing else: a provider, a
// model or a fallback that the decision does not contain is refused before the
// dispatch, and a resolved decision leaves the request without fallbacks.
func TestPreLLMHookRefusesARequestThatIsNotBoundToTheDecision(t *testing.T) {
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if strings.HasSuffix(r.URL.Path, "/admit") {
				_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
				return
			}
			answerConsumption(w, r, "stub-account-a/anything")
			return
		}
		_ = json.NewEncoder(w).Encode(decisionDoc{
			DocumentVersion: 1, Version: 1, ObservedAt: now, MaxAgeSeconds: 60,
			ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a",
		})
	}))
	defer srv.Close()
	p := &Plugin{
		cfg:    Config{ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"}, DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
		client: srv.Client(),
	}

	newRequest := func() *schemas.BifrostRequest {
		return &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{
			Provider: "stub-account-a", Model: "placeholder",
			Fallbacks: []schemas.Fallback{{Provider: "stub-account-b", Model: "anything"}},
		}}
	}
	resolve := func(t *testing.T, req *schemas.BifrostRequest) *schemas.BifrostContext {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a"})
		if err := p.PreRequestHook(ctx, req); err != nil {
			t.Fatalf("PreRequestHook failed: %v", err)
		}
		return ctx
	}

	// The decision binds the request and clears the fallbacks it inherited.
	req := newRequest()
	ctx := resolve(t, req)
	provider, model, fallbacks := req.GetRequestFields()
	if provider != "stub-account-a" || model != "anything" {
		t.Fatalf("the request was bound to %q/%q", provider, model)
	}
	if len(fallbacks) != 0 {
		t.Fatalf("the bound request kept %d fallbacks", len(fallbacks))
	}
	_, shortCircuit, err := p.PreLLMHook(ctx, req)
	if err != nil || shortCircuit != nil {
		t.Fatalf("a bound request was refused: %v %+v", err, shortCircuit)
	}

	// A provider, a model or a fallback that the decision does not contain is
	// refused before the dispatch.
	for name, mutate := range map[string]func(*schemas.BifrostRequest){
		"another provider": func(r *schemas.BifrostRequest) { r.ChatRequest.Provider = "stub-account-b" },
		"another model":    func(r *schemas.BifrostRequest) { r.ChatRequest.Model = "other" },
		"a fallback": func(r *schemas.BifrostRequest) {
			r.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: "stub-account-b", Model: "anything"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := newRequest()
			ctx := resolve(t, req)
			mutate(req)
			_, shortCircuit, err := p.PreLLMHook(ctx, req)
			if err != nil {
				t.Fatalf("PreLLMHook failed: %v", err)
			}
			if shortCircuit == nil || shortCircuit.Error == nil {
				t.Fatalf("a request with %s was not refused", name)
			}
		})
	}

	// A request without a resolved decision is refused as well.
	unresolved := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, unresolvedCircuit, err := p.PreLLMHook(unresolved, newRequest())
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if unresolvedCircuit == nil || unresolvedCircuit.Error == nil {
		t.Fatal("a request without a decision was not refused")
	}
}
