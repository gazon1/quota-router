package quota_decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// fakeController is a Controller that answers the read of a decision and the
// consumption of it. The consumption is atomic: the first caller of a
// decision wins it, the others are refused with the conflict answer. The
// refusal can be made ambiguous on purpose, so the answer the gateway gets
// is one the gateway cannot interpret.
type fakeController struct {
	mu sync.Mutex
	// consumed holds the decisions that were consumed already.
	consumed map[string]bool
	// consumes counts the consumption calls, per decision id.
	consumes map[string]int
	// status is the status of the consumption answer when it is not zero. A
	// status of 500 is an ambiguous answer: the gateway cannot know whether
	// the consumption was written.
	status int
	// deployment is the deployment the consumption answers with.
	deployment string
	// sessions holds the session of every consumption call.
	sessions []string
}

func newFakeController() *fakeController {
	return &fakeController{consumed: map[string]bool{}, consumes: map[string]int{}, deployment: "stub-account-a/anything"}
}

// answerConsumption writes the answer of a successful consumption of a
// decision. The tests that only care about the read of a decision use it, so
// the gateway can consume the decision it read.
func answerConsumption(w http.ResponseWriter, r *http.Request, deployment string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/alias/decisions/"), "/consume")
	var body struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(consumeDoc{
		DecisionID: id, SessionID: body.SessionID, Consumed: true,
		SelectedAlias: "stub-account-a", SelectedProvider: "stub-account-a", SelectedDeployment: deployment,
	})
	return body.SessionID
}

func (c *fakeController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/v1/alias/decisions/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/alias/decisions/"), "/consume")
	if r.Method == http.MethodGet {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(decisionDoc{
			DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
			ChosenDeployment: "stub-account-a/anything", DecisionID: id, SessionID: r.URL.Query().Get("session_id"),
		})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if strings.HasSuffix(path, "/admit") {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"admitted": true, "reason": "", "reset_at": time.Now().UTC().Format(time.RFC3339)})
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.consumes[id]++
	c.sessions = append(c.sessions, body.SessionID)
	status := c.status
	deployment := c.deployment
	won := !c.consumed[id]
	if won && status == 0 {
		c.consumed[id] = true
	}
	c.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{\"error\":\"the controller failed\"}"))
		return
	}
	if !won {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("{\"error\":\"decision already consumed\"}"))
		return
	}
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(consumeDoc{
		DecisionID: id, SessionID: body.SessionID, Consumed: true,
		SelectedAlias: "stub-account-a", SelectedProvider: "stub-account-a", SelectedDeployment: deployment,
	})
}

func (c *fakeController) consumeCount(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.consumes[id]
}

func (c *fakeController) consumeSessions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sessions...)
}

// dispatch runs the whole path of the gateway for one request and reports
// whether the request was allowed to reach a provider.
func dispatch(t *testing.T, p *Plugin, decisionID, sessionID string) (allowed bool, message string) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{defaultDecisionHeader: decisionID, defaultSessionHeader: sessionID})
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
	if err := p.PreRequestHook(ctx, req); err != nil {
		t.Fatalf("PreRequestHook failed: %v", err)
	}
	_, shortCircuit, err := p.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if shortCircuit != nil && shortCircuit.Error != nil {
		return false, shortCircuit.Error.Error.Message
	}
	return true, ""
}

func pluginFor(t *testing.T, controller *fakeController) *Plugin {
	t.Helper()
	srv := httptest.NewServer(controller)
	t.Cleanup(srv.Close)
	return &Plugin{
		cfg: Config{
			ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: srv.Client(),
	}
}

// The decision is consumed by the Controller before the dispatch, and the
// answer of the consumption is the deployment the request is bound to.
func TestTheDecisionIsConsumedBeforeTheDispatch(t *testing.T) {
	controller := newFakeController()
	p := pluginFor(t, controller)
	allowed, message := dispatch(t, p, "dec-a", "sess-a")
	if !allowed {
		t.Fatalf("the request was refused: %s", message)
	}
	if got := controller.consumeCount("dec-a"); got != 1 {
		t.Fatalf("the consumption was called %d times, want 1", got)
	}
	if sessions := controller.consumeSessions(); len(sessions) != 1 || sessions[0] != "sess-a" {
		t.Fatalf("the consumption carried the sessions %v, want [sess-a]", sessions)
	}
}

// A decision is one-shot. The second dispatch of the same decision is
// refused by the Controller, so the gateway never reaches a provider with it.
func TestAReplayedDecisionIsRefusedBeforeAnyProviderIsCalled(t *testing.T) {
	controller := newFakeController()
	p := pluginFor(t, controller)
	if allowed, message := dispatch(t, p, "dec-a", "sess-a"); !allowed {
		t.Fatalf("the first dispatch was refused: %s", message)
	}
	allowed, message := dispatch(t, p, "dec-a", "sess-a")
	if allowed {
		t.Fatal("the replayed decision was dispatched a second time")
	}
	if !strings.Contains(message, "consumed already") {
		t.Fatalf("the replay was refused with %q, want the reason of the consumed decision", message)
	}
}

// Two dispatches of the same decision race for it: exactly one of them wins
// the consumption, and the loser is refused before any provider is called.
func TestTwoConcurrentDispatchesOfOneDecisionHaveOneWinner(t *testing.T) {
	controller := newFakeController()
	p := pluginFor(t, controller)
	const racers = 8
	var wg sync.WaitGroup
	results := make([]bool, racers)
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{defaultDecisionHeader: "dec-a", defaultSessionHeader: "sess-a"})
			req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
			if err := p.PreRequestHook(ctx, req); err != nil {
				t.Errorf("PreRequestHook failed: %v", err)
				return
			}
			_, shortCircuit, err := p.PreLLMHook(ctx, req)
			if err != nil {
				t.Errorf("PreLLMHook failed: %v", err)
				return
			}
			results[i] = shortCircuit == nil
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, allowed := range results {
		if allowed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("%d dispatches of one decision were allowed, want exactly 1", winners)
	}
}

// The outcome of a consumption that the Controller cannot answer is
// ambiguous: the consumption may have been written before the answer was
// lost. The request is refused, no provider is called, and the decision is
// not consumed a second time - a repeated consumption cannot resolve the
// ambiguity, it can only burn the decision of another dispatch.
func TestAnAmbiguousConsumptionIsRefusedAndIsNotRepeated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"the controller failed", http.StatusInternalServerError},
		{"the controller is unavailable", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newFakeController()
			controller.status = tc.status
			p := pluginFor(t, controller)
			allowed, message := dispatch(t, p, "dec-a", "sess-a")
			if allowed {
				t.Fatal("the request was dispatched after an ambiguous consumption")
			}
			if !strings.Contains(message, "ambiguous") {
				t.Fatalf("the request was refused with %q, want the ambiguous reason", message)
			}
			if got := controller.consumeCount("dec-a"); got != 1 {
				t.Fatalf("the consumption was called %d times, want exactly 1", got)
			}
		})
	}
}

// A lost connection is ambiguous in the same way as a failed answer.
func TestALostConnectionIsRefusedAsAmbiguous(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(decisionDoc{
				DocumentVersion: 1, Version: 1, ObservedAt: time.Now().UTC(), MaxAgeSeconds: 60,
				ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a",
			})
			return
		}
		// The connection is closed without an answer.
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	p := &Plugin{
		cfg: Config{
			ControllerURL: srv.URL, ProviderInstances: []string{"stub-account-a", "stub-account-b"},
			DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
		},
		client: srv.Client(),
	}
	allowed, message := dispatch(t, p, "dec-a", "sess-a")
	if allowed {
		t.Fatal("the request was dispatched after a lost connection")
	}
	if !strings.Contains(message, "ambiguous") {
		t.Fatalf("the request was refused with %q, want the ambiguous reason", message)
	}
}

// A new dispatch carries a new decision: the refusal of a replayed decision
// does not burn the decisions of the dispatches that follow it.
func TestAFreshDecisionIsDispatchedAfterARefusedReplay(t *testing.T) {
	controller := newFakeController()
	p := pluginFor(t, controller)
	if allowed, message := dispatch(t, p, "dec-a", "sess-a"); !allowed {
		t.Fatalf("the first dispatch was refused: %s", message)
	}
	if allowed, _ := dispatch(t, p, "dec-a", "sess-a"); allowed {
		t.Fatal("the replayed decision was dispatched a second time")
	}
	allowed, message := dispatch(t, p, "dec-b", "sess-a")
	if !allowed {
		t.Fatalf("the dispatch of the fresh decision was refused: %s", message)
	}
}

// The deployment of the request is the deployment the Controller consumed.
// A decision document that names another deployment than the consumption is a
// broken contract, and the request is refused rather than dispatched to a
// deployment nobody consumed.
func TestTheConsumedDeploymentIsTheDeploymentOfTheRequest(t *testing.T) {
	controller := newFakeController()
	controller.deployment = "stub-account-b/anything"
	p := pluginFor(t, controller)
	allowed, message := dispatch(t, p, "dec-a", "sess-a")
	if allowed {
		t.Fatal("the request was dispatched to a deployment the decision does not name")
	}
	if !strings.Contains(message, "consumed deployment") {
		t.Fatalf("the request was refused with %q, want the mismatch of the deployment", message)
	}
}
