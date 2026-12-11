package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

// consumeTestStore opens a migrated controller store with one fresh decision
// of session-a and one stale decision of the same session.
func consumeTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "consume.db")
	s, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, slog.Default())
	require.NoError(t, err, "open the store")
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Migrate(context.Background()), "migrate the store")

	now := time.Now().UTC()
	decision := func(id string, createdAt time.Time) store.RoutingDecisionRecord {
		return store.RoutingDecisionRecord{
			DecisionID:         id,
			PolicyVersion:      "routing.v1",
			SessionID:          "session-a",
			SelectedAlias:      "managed",
			SelectedProvider:   "openai",
			SelectedDeployment: "openai/slice-upstream-b",
			Payload:            `{"decision_id":"` + id + `"}`,
			CreatedAt:          createdAt,
		}
	}
	require.NoError(t, s.SaveRoutingDecision(context.Background(), decision("dec-a", now)), "save the decision")
	require.NoError(t, s.SaveRoutingDecision(context.Background(), decision("dec-stale", now.Add(-time.Hour))), "save the stale decision")
	require.NoError(t, s.SaveRoutingDecision(context.Background(), decision("dec-future", now.Add(time.Hour))), "save the future decision")
	legacy := decision("dec-legacy", now)
	legacy.SelectedDeployment = ""
	require.NoError(t, s.SaveRoutingDecision(context.Background(), legacy), "save the legacy decision")
	return s, path
}

// consume posts one consumption request and returns the answer.
func consume(t *testing.T, srv *Server, path, sessionID, token string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"session_id":"` + sessionID + `"}`
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// The consumption of a decision is won once: the winner learns the route the
// decision names, and every later attempt is refused.
func TestAliasDecisionConsumeWinsOnce(t *testing.T) {
	s, _ := consumeTestStore(t)
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: s, Decisions: s})

	w := consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", testRoutingToken)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var answer struct {
		DecisionID         string `json:"decision_id"`
		SessionID          string `json:"session_id"`
		Consumed           bool   `json:"consumed"`
		SelectedAlias      string `json:"selected_alias"`
		SelectedProvider   string `json:"selected_provider"`
		SelectedDeployment string `json:"selected_deployment"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	assert.Equal(t, "dec-a", answer.DecisionID)
	assert.Equal(t, "session-a", answer.SessionID)
	assert.True(t, answer.Consumed, "the answer does not prove the consumption")
	assert.Equal(t, "managed", answer.SelectedAlias)
	assert.Equal(t, "openai", answer.SelectedProvider)
	assert.Equal(t, "openai/slice-upstream-b", answer.SelectedDeployment)

	// The second attempt of the same decision is refused: the decision serves
	// one dispatch.
	w = consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	// A decision of another session is absent, not consumed.
	w = consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-b", testRoutingToken)
	assert.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

	// An unknown decision is absent as well.
	w = consume(t, srv, "/v1/alias/decisions/dec-unknown/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

	// A stale decision cannot be consumed at all.
	w = consume(t, srv, "/v1/alias/decisions/dec-stale/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	// A decision of the future is not fresh either: the endpoint refuses it
	// on its own, without the gateway reading the decision first.
	w = consume(t, srv, "/v1/alias/decisions/dec-future/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	// A decision that names no deployment identity cannot be enforced by the
	// gateway, so it is not consumed.
	w = consume(t, srv, "/v1/alias/decisions/dec-legacy/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	count, err := s.RoutingDecisionConsumptionCount(context.Background())
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 1, count, "a refused consumption wrote a record")
}

// The consume endpoint is an authenticated route like every other one.
func TestAliasDecisionConsumeRequiresTheToken(t *testing.T) {
	s, _ := consumeTestStore(t)
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: s, Decisions: s})

	w := consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", "")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "body=%s", w.Body.String())

	w = consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", "wrong")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "body=%s", w.Body.String())

	count, err := s.RoutingDecisionConsumptionCount(context.Background())
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "an unauthorized request wrote a record")
}

// A malformed request is refused before anything is consumed.
func TestAliasDecisionConsumeRejectsAMalformedRequest(t *testing.T) {
	s, _ := consumeTestStore(t)
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: s, Decisions: s})

	for _, body := range []string{`{}`, `{"session_id":""}`, `{"session_id":"session-a","extra":1}`, `not json`} {
		req := httptest.NewRequest(http.MethodPost, "/v1/alias/decisions/dec-a/consume", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testRoutingToken)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "body=%q answer=%s", body, w.Body.String())
	}

	count, err := s.RoutingDecisionConsumptionCount(context.Background())
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "a malformed request wrote a record")
}

// Without a store there is nothing that could consume a decision, so the
// route refuses instead of answering as if the decision was consumed.
func TestAliasDecisionConsumeWithoutAStore(t *testing.T) {
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken})
	w := consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", testRoutingToken)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "body=%s", w.Body.String())
}

// The consume path has one method: a read of it is a method mismatch, not a
// read of a decision.
func TestAliasDecisionConsumeRejectsTheWrongMethod(t *testing.T) {
	s, _ := consumeTestStore(t)
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: s, Decisions: s})

	req := httptest.NewRequest(http.MethodGet, "/v1/alias/decisions/dec-a/consume", nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "body=%s", w.Body.String())

	// The read of the decision itself still works and stays read-only.
	req = httptest.NewRequest(http.MethodGet, "/v1/alias/decisions/dec-a?session_id=session-a", nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	count, err := s.RoutingDecisionConsumptionCount(context.Background())
	require.NoError(t, err, "RoutingDecisionConsumptionCount")
	assert.EqualValues(t, 0, count, "the read of a decision wrote a record")
}

// The consumption is written by the controller, not by the gateway, so the
// record is there after the request is answered.
func TestAliasDecisionConsumeIsDurable(t *testing.T) {
	s, path := consumeTestStore(t)
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: s, Decisions: s})

	w := consume(t, srv, "/v1/alias/decisions/dec-a/consume", "session-a", testRoutingToken)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	record, ok, err := s.RoutingDecisionConsumption(context.Background(), "dec-a")
	require.NoError(t, err, "RoutingDecisionConsumption")
	require.True(t, ok, "the consumption was not recorded")
	assert.Equal(t, "session-a", record.SessionID)

	// A second controller on the same database sees the same record: the
	// guarantee is not the memory of one process.
	other, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, slog.Default())
	require.NoError(t, err, "open the second controller")
	t.Cleanup(func() { other.Close() })
	_, ok, err = other.RoutingDecisionConsumption(context.Background(), "dec-a")
	require.NoError(t, err, "RoutingDecisionConsumption")
	assert.True(t, ok, "the second controller does not see the consumption")
}
