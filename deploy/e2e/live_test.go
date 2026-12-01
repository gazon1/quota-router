//go:build e2e

// Live verification of an already configured deployment (issue #76).
//
// run-e2e.sh proves that the deployment works against a provider double. This
// file is the other half of the acceptance criterion: the same verification
// against the deployment the operator actually configured, with the credentials
// that deployment uses.
//
// Nothing here is destructive. The deployment is not started, stopped or
// reconfigured: the check only reads the status, asks for one route, calls the
// proxy with the alias that route returned and reports one usage attempt - the
// same traffic the agent produces in production. The only additions to the
// deployment's state are one routing decision and one usage row; the session
// pin the route created is deleted again at the end of the run, and also when
// the run fails earlier.
//
// It is off unless QUOTA_ROUTER_LIVE=1: the ordinary smoke run must never
// reach a real provider.
//
// Every request the verification makes on its own carries a deadline: a
// deployment that accepts the connection and then stalls is a failure, not a
// run that hangs.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// liveClient is the client the verification's own requests use.
//
// It has a timeout of its own: a controller that accepts the connection and
// then stalls must not hang the run forever. The agent client has its own
// timeout, but that one covers the route and the proxy call only.
var liveClient = &http.Client{Timeout: 30 * time.Second}

// liveConfig points at the configured deployment and says how to talk to it.
type liveConfig struct {
	controllerURL string
	proxyURL      string
	token         string
	proxyKey      string
	taskClass     string
	session       string
	prompt        string
	// overrideAlias names the route the run asks for, when the deployment runs
	// in manual mode and makes no automatic selection. Empty means the run
	// asks for a policy route, which is what a deployment in shadow or active
	// mode answers.
	overrideAlias    string
	overrideProvider string
}

// liveConfigFromEnv reads the deployment's endpoints and credentials. The
// defaults match the production compose file (deploy/compose.yaml): the
// controller on 127.0.0.1:8080 and the proxy on 127.0.0.1:4000.
//
// The controller has no unauthenticated mode, so the token is the deployment's
// own QUOTA_ROUTER_AUTH__TOKEN. The proxy key is the proxy's master key.
//
// The session id is always one this run made up. A session of the operator's
// own would keep its pin renewed or replaced by the route, and the run
// promises to leave the deployment as it found it.
func liveConfigFromEnv(t *testing.T) liveConfig {
	t.Helper()
	cfg := liveConfig{
		controllerURL: envOr("QUOTA_ROUTER_LIVE_URL", "http://127.0.0.1:8080"),
		proxyURL:      envOr("QUOTA_ROUTER_LIVE_PROXY_URL", "http://127.0.0.1:4000"),
		token:         os.Getenv("QUOTA_ROUTER_LIVE_TOKEN"),
		proxyKey:      os.Getenv("QUOTA_ROUTER_LIVE_PROXY_KEY"),
		taskClass:     envOr("QUOTA_ROUTER_LIVE_TASK_CLASS", string(routing.TaskRoutine)),
		prompt:        envOr("QUOTA_ROUTER_LIVE_PROMPT", "ping"),
		overrideAlias: os.Getenv("QUOTA_ROUTER_LIVE_OVERRIDE_ALIAS"),
		// The provider is optional: the catalogue maps the alias to exactly one
		// provider, so the alias alone names the route.
		overrideProvider: os.Getenv("QUOTA_ROUTER_LIVE_OVERRIDE_PROVIDER"),
		// A session id that is unique per run, so a decision from an earlier
		// run is never mistaken for this one's and the session of the
		// operator is never touched.
		session: "live-smoke-" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}
	if !routing.TaskClass(cfg.taskClass).Known() {
		t.Fatalf("QUOTA_ROUTER_LIVE_TASK_CLASS %q is not a known task class", cfg.taskClass)
	}
	return cfg
}

// TestLiveConfiguredDeployment drives the configured deployment the way the
// agent does: one route, one direct proxy call with the alias that route
// returned, one usage report correlated by the decision and request ids.
//
// The deployment is left exactly as it was found.
func TestLiveConfiguredDeployment(t *testing.T) {
	if os.Getenv("QUOTA_ROUTER_LIVE") != "1" {
		t.Skip("the live verification is off; set QUOTA_ROUTER_LIVE=1 to run it against the configured deployment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cfg := liveConfigFromEnv(t)
	client := &agent.Client{
		ControllerURL: cfg.controllerURL,
		ProxyURL:      cfg.proxyURL,
		Token:         settings.Secret(cfg.token),
		ProxyKey:      settings.Secret(cfg.proxyKey),
		HTTP:          &http.Client{Timeout: 2 * time.Minute},
	}

	var reply agent.Reply

	// The status check gates the rest of the run: a controller that does not
	// report its providers is broken, and the run must not go on to spend real
	// quota on a request the deployment cannot account for.
	if ok := t.Run("the controller reports its providers", func(t *testing.T) {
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
		decode(t, liveGet(t, ctx, cfg.controllerURL+"/v1/status", cfg.token), &out)
		if len(out.Providers) == 0 {
			t.Fatal("the controller reported no provider")
		}
		for _, p := range out.Providers {
			quota, health := "none", "none"
			if p.Quota != nil {
				quota = p.Quota.State
				if p.Quota.UnknownReason != "" {
					quota += " (" + p.Quota.UnknownReason + ")"
				}
			}
			if p.Health != nil {
				health = p.Health.State
				if p.Health.Reason != "" {
					health += " (" + p.Health.Reason + ")"
				}
			}
			t.Logf("provider %s: quota %s, health %s", p.Provider, quota, health)
		}
	}); !ok {
		t.Fatal("the controller does not report its providers")
	}

	// The route pins this session to the provider it picked. The deployment
	// is left as it was found, so the pin is deleted again. The cleanup is
	// registered before the route is asked for: the controller can create the
	// pin and lose the answer on the way back, and a pin of a session the run
	// never saw would stay in the deployment's database. Releasing a session
	// that has no pin is safe, so the cleanup can always run.
	released := false
	routeAnswered := false
	t.Cleanup(func() {
		if released {
			return
		}
		// The run's context is already cancelled by the time the cleanup
		// runs, so the release gets a context of its own with a deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := releaseLiveSession(ctx, cfg); err != nil {
			if routeAnswered {
				t.Errorf("release the temporary session: %v", err)
			} else {
				// The route never came back, so the deployment may not have
				// been reachable at all. The failure is already reported.
				t.Logf("release the temporary session: %v", err)
			}
		}
	})

	// The route is acquired in the test's own scope, not in a subtest: every
	// later step needs it, and a failed route must stop the run instead of
	// failing again with an empty alias.
	request := routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    cfg.session,
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskClass(cfg.taskClass),
	}
	// A deployment in manual mode makes no automatic selection, so the run
	// names the route it wants. The alias is still the controller's answer:
	// the run never chooses a model of its own.
	if cfg.overrideAlias != "" {
		request.Override = &routing.ManualOverride{Provider: cfg.overrideProvider, ModelAlias: cfg.overrideAlias}
	}
	routed, err := client.Route(ctx, request)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	routeAnswered = true
	if routed.Alias == "" || routed.Provider == "" || routed.DecisionID == "" {
		t.Fatalf("the route is incomplete: alias %q, provider %q, decision %q", routed.Alias, routed.Provider, routed.DecisionID)
	}
	t.Logf("the controller routed the request to %s/%s", routed.Provider, routed.Alias)
	// The route must answer what the run asked for: the alias it named and the
	// provider that serves it. A route that names the underlying model id
	// instead of the routing alias would be masked by a proxy that serves both,
	// and a route that answers with the right alias under another provider
	// sends the traffic to the wrong provider.
	if msg := routeMismatch(routed.Alias, routed.Provider, cfg.overrideAlias, cfg.overrideProvider); msg != "" {
		t.Fatal(msg)
	}

	// The proxy call is made in the test's own scope, like the route: the
	// report below carries what it answered, so a failed call must stop the
	// run instead of reporting an attempt that never happened.
	body, err := json.Marshal(map[string]any{
		// The agent replaces the model with the alias the controller
		// returned, so the name here is only a placeholder.
		"model":    "replaced-by-the-agent-client",
		"messages": []map[string]string{{"role": "user", "content": cfg.prompt}},
	})
	if err != nil {
		t.Fatalf("encode the call: %v", err)
	}
	reply, _, err = client.ChatAttempt(ctx, routed, body)
	if err != nil {
		t.Fatalf("call the proxy: %v", err)
	}
	if reply.Status < 200 || reply.Status >= 300 {
		t.Fatalf("the proxy answered %d (error class %q) for the alias %q%s",
			reply.Status, reply.ErrorClass, routed.Alias, aliasHint(reply.Status))
	}

	t.Run("the usage report is accepted", func(t *testing.T) {
		attempt := reply.Attempt(1)
		if err := client.Report(ctx, routed, attempt); err != nil {
			t.Fatalf("report: %v", err)
		}
		// The endpoint deduplicates on (request_id, attempt): a repeated report
		// is a success that stores nothing, so it must not be an error.
		if err := client.Report(ctx, routed, attempt); err != nil {
			t.Fatalf("repeat the report: %v", err)
		}
	})

	t.Run("the decision is on record", func(t *testing.T) {
		var out struct {
			Decisions []struct {
				DecisionID       string `json:"decision_id"`
				SessionID        string `json:"session_id"`
				SelectedAlias    string `json:"selected_alias"`
				SelectedProvider string `json:"selected_provider"`
			} `json:"decisions"`
		}
		decode(t, liveGet(t, ctx, cfg.controllerURL+"/v1/routing/decisions", cfg.token), &out)
		for _, d := range out.Decisions {
			if d.DecisionID != routed.DecisionID {
				continue
			}
			if d.SessionID != cfg.session {
				t.Errorf("the decision carries the session %q, want %q", d.SessionID, cfg.session)
			}
			if d.SelectedAlias != routed.Alias {
				t.Errorf("the decision carries the alias %q, want %q", d.SelectedAlias, routed.Alias)
			}
			if d.SelectedProvider != routed.Provider {
				t.Errorf("the decision carries the provider %q, want %q", d.SelectedProvider, routed.Provider)
			}
			return
		}
		t.Errorf("the decision %s is not among the last %d decisions", routed.DecisionID, len(out.Decisions))
	})

	t.Run("the temporary session is released", func(t *testing.T) {
		if err := releaseLiveSession(ctx, cfg); err != nil {
			t.Fatalf("release the temporary session: %v", err)
		}
		released = true
	})
}

// releaseLiveSession deletes the pin the route put on the session.
//
// The deployment is left as it was found, so the pin is deleted again: the
// next decision for this session starts from the normal candidate set.
//
// The request carries a context and goes through liveClient, so a deployment
// that stalls is a failure with a deadline and not a cleanup that hangs.
func releaseLiveSession(ctx context.Context, cfg liveConfig) error {
	url := cfg.controllerURL + "/v1/sessions/" + pathEscape(cfg.session) + "/release"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return fmt.Errorf("build the release request: %w", err)
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := liveClient.Do(req)
	if err != nil {
		return fmt.Errorf("release the session: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read the release answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the release answered %d", resp.StatusCode)
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return fmt.Errorf("decode the release answer: %w", err)
	}
	if out.Status != "released" {
		return fmt.Errorf("the release answered %q, want %q", out.Status, "released")
	}
	return nil
}

// pathEscape escapes a path segment. The session id is the only part of the
// release path that is not a fixed one.
func pathEscape(segment string) string {
	return url.PathEscape(segment)
}

// aliasHint explains what a rejected alias means. LiteLLM resolves a request
// by model name and this version has no alias map, so an alias the proxy does
// not list is a configuration gap and not a provider failure: the proxy needs
// an entry of its own for that name.
func aliasHint(status int) string {
	if status == http.StatusBadRequest {
		return "; the proxy resolves requests by model name, so it has to serve this alias as a model_name of its own - an operator whose catalogue names other aliases adds an entry per alias (deploy/litellm-config.yaml)"
	}
	return ""
}

// liveGet reads a JSON endpoint of the configured deployment. The body is not
// printed when the call fails: it may carry provider content.
//
// The request carries the run's context and goes through liveClient, so a
// deployment that stalls is a failure with a deadline and not a run that hangs.
func liveGet(t *testing.T, ctx context.Context, url, token string) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build the request for %s: %v", url, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := liveClient.Do(req)
	if err != nil {
		t.Fatalf("call %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s answered %d", url, resp.StatusCode)
	}
	return body
}

// decode reads a JSON payload into out.
func decode(t *testing.T, payload []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(payload, out); err != nil {
		t.Fatalf("decode the response: %v", err)
	}
}
