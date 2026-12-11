package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/store"
)

// The Codex Router hook asks the controller for one decision per managed
// dispatch and then confirms that decision before the request leaves the
// router. These tests pin the two calls of that contract: the route request
// and the decision readback.
func TestCodexRouterHookGetsOneDecisionAndItsDeployment(t *testing.T) {
	cfg := testRoutingConfig()
	st := &fakeStore{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	// The route request of the hook carries the session, the declared
	// capabilities and the requested alias. Nothing else.
	w := postSelect(t, srv, testRoutingToken, hookRouteRequest("hook-session"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	decisionID := selectField(t, w, "decision_id")
	assert.Equal(t, "cc-coding", selectField(t, w, "selected_alias"))
	require.Len(t, st.decisions, 1, "one route request must produce exactly one decision")
	assert.Equal(t, decisionID, st.decisions[0].DecisionID)
	assert.Equal(t, "hook-session", st.decisions[0].SessionID)

	// The decision readback of the hook answers with the deployment the
	// controller chose and with the freshness bound the hook checks.
	doc := aliasDecision(t, srv, decisionID, "hook-session")
	assert.Equal(t, decisionID, doc.DecisionID)
	assert.Equal(t, "hook-session", doc.SessionID)
	assert.Equal(t, "openai/glyph:free", doc.ChosenDeployment)
	assert.False(t, doc.ObservedAt.IsZero())
	assert.Greater(t, doc.MaxAgeSeconds, 0)

	// The decision belongs to the session that asked for it: another session
	// cannot read it, so the hook cannot attach a decision of another session.
	w = getAliasDecision(t, srv, decisionID, "other-session")
	assert.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

	// A decision that does not exist is not found either.
	w = getAliasDecision(t, srv, "no-such-decision", "hook-session")
	assert.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
}

// A controller that cannot choose a route refuses the request, so the hook
// stops the dispatch instead of calling an upstream without a decision.
func TestCodexRouterHookRouteRequestFailsClosed(t *testing.T) {
	cfg := testRoutingConfig()
	st := &fakeStore{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaExhausted, 0)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	w := postSelect(t, srv, testRoutingToken, hookRouteRequest("hook-session"))
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
	// The refusal is recorded for the audit trail, but it carries no route:
	// the decision readback refuses it, so the hook cannot attach it.
	require.Len(t, st.decisions, 1)
	assert.Empty(t, st.decisions[0].SelectedAlias)
	assert.Empty(t, st.decisions[0].SelectedDeployment)
	// The readback marks the refusal as the no-route marker, and the hook
	// refuses a document that carries it.
	doc := aliasDecision(t, srv, st.decisions[0].DecisionID, "hook-session")
	assert.Equal(t, "__no_route__", doc.ChosenDeployment)
}

// The route request is a routing boundary: it carries routing metadata only.
// A request that smuggles content into it is rejected at the contract
// boundary, so no prompt, transcript or tool argument can reach the
// controller through the hook.
func TestCodexRouterHookRouteRequestCarriesRoutingMetadataOnly(t *testing.T) {
	cfg := testRoutingConfig()
	st := &fakeStore{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	for _, body := range []string{
		"{\"version\":1,\"session_id\":\"hook-session\",\"capabilities\":{},\"prompt\":\"secret\"}",
		"{\"version\":1,\"session_id\":\"hook-session\",\"capabilities\":{},\"messages\":[{\"role\":\"user\",\"content\":\"secret\"}]}",
	} {
		w := postSelect(t, srv, testRoutingToken, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	}
	assert.Empty(t, st.decisions, "a rejected route request must not record a decision")
}

// The decision readback is behind the bearer token like every other API
// route, so a hook without a token cannot read a decision.
func TestCodexRouterHookDecisionReadbackRequiresAuth(t *testing.T) {
	cfg := testRoutingConfig()
	st := &fakeStore{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	w := postSelect(t, srv, testRoutingToken, hookRouteRequest("hook-session"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	decisionID := selectField(t, w, "decision_id")

	req := httptest.NewRequest(http.MethodGet, "/v1/alias/decisions/"+decisionID+"?session_id=hook-session", nil)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

// hookRouteRequest is the route request of the Codex Router hook: the
// session, the declared capabilities and the requested alias.
func hookRouteRequest(sessionID string) string {
	return "{\"version\":1,\"session_id\":\"" + sessionID + "\",\"capabilities\":{\"streaming\":true,\"tool_calling\":true},\"override\":{\"model_alias\":\"cc-coding\"}}"
}

// selectField reads one field of the decision of a route response.
func selectField(t *testing.T, w *httptest.ResponseRecorder, field string) string {
	t.Helper()
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	decision, ok := resp["decision"].(map[string]any)
	require.True(t, ok, "body=%s", w.Body.String())
	value, _ := decision[field].(string)
	return value
}

func aliasDecision(t *testing.T, srv *Server, decisionID, sessionID string) aliasstate.DecisionDoc {
	t.Helper()
	w := getAliasDecision(t, srv, decisionID, sessionID)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var doc aliasstate.DecisionDoc
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
	return doc
}

func getAliasDecision(t *testing.T, srv *Server, decisionID, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/v1/alias/decisions/" + decisionID + "?session_id=" + sessionID
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}
