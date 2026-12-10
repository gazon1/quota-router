package aliasstate_test

// The restart path across the real components: a real SQLite store, the real
// publisher, the real HTTP handler and a reopen of the same database file. The
// in-memory fake tests prove the publisher's logic; this proves the wiring a
// restart actually goes through.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/store"
)

func TestAliasStateSurvivesRealRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restart.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := time.Now().UTC()
	doc := aliasstate.DecisionDoc{
		Version:          3,
		ObservedAt:       now,
		MaxAgeSeconds:    600,
		ChosenDeployment: "openai/slice-upstream-a",
		DecisionID:       "d-1",
	}

	// First process: publish through the real store.
	first, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, log)
	require.NoError(t, err)
	require.NoError(t, first.Migrate(ctx))
	pub := aliasstate.NewPublisher().WithStore(first)
	require.NoError(t, pub.Rehydrate(ctx), "empty database rehydrates as no state")
	require.NoError(t, pub.Publish(ctx, doc))
	first.Close()

	const token = "integration-token"
	// Second process: the same file, a fresh publisher, the real HTTP route.
	second, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, log)
	require.NoError(t, err)
	defer second.Close()
	require.NoError(t, second.Migrate(ctx))
	restarted := aliasstate.NewPublisher().WithStore(second)
	require.NoError(t, restarted.Rehydrate(ctx))
	srv := server.New(log, server.Options{AliasPublisher: restarted, AuthToken: token})

	req := httptest.NewRequest(http.MethodGet, "/v1/alias/state", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var got aliasstate.DecisionDoc
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, doc.Version, got.Version)
	assert.Equal(t, doc.ChosenDeployment, got.ChosenDeployment)
	assert.Equal(t, doc.DecisionID, got.DecisionID)

	// The plugin's rollback check compares versions: the restored one must not
	// go backwards, so the next publish is version+1.
	require.NoError(t, restarted.Publish(ctx, aliasstate.DecisionDoc{
		ObservedAt: now, MaxAgeSeconds: 600, ChosenDeployment: "openai/slice-upstream-b",
	}))
	assert.Equal(t, doc.Version+1, restarted.Get().Version)

	// An expired doc is not served after a restart either.
	expired := aliasstate.NewPublisher().WithStore(second)
	require.NoError(t, expired.Publish(ctx, aliasstate.DecisionDoc{
		ObservedAt: now.Add(-time.Hour), MaxAgeSeconds: 60, ChosenDeployment: "openai/slice-upstream-a",
	}))
	third := aliasstate.NewPublisher().WithStore(second)
	require.NoError(t, third.Rehydrate(ctx))
	assert.Nil(t, third.Get(), "an expired persisted doc must not be served")
}

// The request-scoped endpoint reads the real decision table and binds the id to
// the session. Two sessions that chose different deployments keep those choices
// independently; another session's id reads as absent.
func TestAliasDecisionEndpointIsSessionScoped(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "decisions.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(store.Config{Path: path, BusyTimeout: 5 * time.Second}, log)
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.Migrate(ctx))

	now := time.Now().UTC()
	for _, rec := range []store.RoutingDecisionRecord{
		{DecisionID: "dec-a", PolicyVersion: "routing.v1", SessionID: "session-a", SelectedAlias: "alias-a", SelectedDeployment: "provider/deployment-a", Payload: `{"decision_id":"dec-a"}`, CreatedAt: now},
		{DecisionID: "dec-b", PolicyVersion: "routing.v1", SessionID: "session-b", SelectedAlias: "alias-b", SelectedDeployment: "provider/deployment-b", Payload: `{"decision_id":"dec-b"}`, CreatedAt: now},
	} {
		require.NoError(t, st.CommitRouteOutcome(ctx, store.RouteOutcome{Decision: rec}))
	}

	srv := server.New(log, server.Options{Store: st, AuthToken: "token"})
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	for _, tc := range []struct {
		path       string
		status     int
		decision   string
		session    string
		deployment string
	}{
		{"/v1/alias/decisions/dec-a?session_id=session-a", http.StatusOK, "dec-a", "session-a", "provider/deployment-a"},
		{"/v1/alias/decisions/dec-b?session_id=session-b", http.StatusOK, "dec-b", "session-b", "provider/deployment-b"},
		{"/v1/alias/decisions/dec-b?session_id=session-a", http.StatusNotFound, "", "", ""},
	} {
		w := get(tc.path)
		require.Equal(t, tc.status, w.Code, "path=%s body=%s", tc.path, w.Body.String())
		if tc.status != http.StatusOK {
			continue
		}
		var doc aliasstate.DecisionDoc
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
		assert.Equal(t, tc.decision, doc.DecisionID)
		assert.Equal(t, tc.session, doc.SessionID)
		assert.Equal(t, tc.deployment, doc.ChosenDeployment)
	}
}
