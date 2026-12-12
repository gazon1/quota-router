package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/store"
)

func newAdmissionServer(t *testing.T, budgetPolicy budget.Policy, withConsumer, withBudget bool) (*Server, *store.Store) {
	t.Helper()
	st, _ := store.Open(store.Config{Path: t.TempDir() + "/test.db", BusyTimeout: 5 * time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if st == nil {
		t.Fatal("store open failed")
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		AuthToken: "token",
		Config:    config.Default(),
		Store:     st,
	}
	if withConsumer {
		opts.Store = st
	}
	if withBudget {
		bs, err := budget.NewService(budgetPolicy, st)
		if err != nil {
			t.Fatal(err)
		}
		opts.BudgetService = bs
	}
	srv := New(nil, opts)
	return srv, st
}

func saveConsumedDecision(t *testing.T, st *store.Store, decisionID, sessionID string, maxAge time.Duration) {
	t.Helper()
	now := time.Now().UTC()
	if err := st.SaveRoutingDecision(context.Background(), store.RoutingDecisionRecord{
		DecisionID:         decisionID,
		PolicyVersion:      "v1",
		SessionID:          sessionID,
		SelectedAlias:      "cc-coding",
		SelectedProvider:   "commandcode",
		SelectedDeployment: "commandcode-account-a/glyph:free",
		Payload:            "{}",
		CreatedAt:          now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConsumeRoutingDecision(context.Background(), decisionID, sessionID, maxAge); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionEndpointBasic(t *testing.T) {
	policy := budget.Policy{Timezone: "UTC", Providers: map[string]int{"commandcode": 10}}
	srv, st := newAdmissionServer(t, policy, true, true)
	saveConsumedDecision(t, st, "dec-1", "sess-1", time.Minute)

	req := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-1/admit", bytes.NewBufferString(`{"session_id":"sess-1","attempt_id":"attempt-1"}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body["admitted"] != true {
		t.Fatalf("body=%v", body)
	}

	// replay
	req2 := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-1/admit", bytes.NewBufferString(`{"session_id":"sess-1","attempt_id":"attempt-2"}`))
	req2.Header.Set("Authorization", "Bearer token")
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusConflict {
		t.Fatalf("replay status=%d", rr2.Code)
	}
}

func TestAdmissionEndpointConcurrentClaim(t *testing.T) {
	policy := budget.Policy{Timezone: "UTC"}
	srv, st := newAdmissionServer(t, policy, true, true)
	saveConsumedDecision(t, st, "dec-2", "sess-2", time.Minute)

	var wg sync.WaitGroup
	results := make([]int, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := `{"session_id":"sess-2","attempt_id":"attempt-` + string(rune('a'+i)) + `"}`
			req := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-2/admit", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer token")
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, req)
			results[i] = rr.Code
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, c := range results {
		if c == http.StatusOK {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("wins=%d results=%v", wins, results)
	}
}

func TestAdmissionEndpointBudgetExhausted(t *testing.T) {
	policy := budget.Policy{Timezone: "UTC", Providers: map[string]int{"commandcode": 1}}
	srv, st := newAdmissionServer(t, policy, true, true)
	saveConsumedDecision(t, st, "dec-3", "sess-3", time.Minute)

	for i := 0; i < 2; i++ {
		// need separate consumed decisions
		id := "dec-3b"
		if i == 0 {
			id = "dec-3"
		}
		_ = id
	}
	// first
	req := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-3/admit", bytes.NewBufferString(`{"session_id":"sess-3","attempt_id":"a1"}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", rr.Code, rr.Body.String())
	}
	// second needs another consumed decision
	saveConsumedDecision(t, st, "dec-3c", "sess-3c", time.Minute)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-3c/admit", bytes.NewBufferString(`{"session_id":"sess-3c","attempt_id":"a2"}`))
	req2.Header.Set("Authorization", "Bearer token")
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d body=%s", rr2.Code, rr2.Body.String())
	}
}

