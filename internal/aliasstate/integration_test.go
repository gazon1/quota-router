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
