package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/application"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// fakeShadowStore serves the shadow report from in-memory rows.
type fakeShadowStore struct {
	*fakeStore
	shadows []store.ShadowDecisionRecord
	usage   []store.UsageRecord
}

func (f *fakeShadowStore) ShadowDecisions(_ context.Context, since, until time.Time, limit int) ([]store.ShadowDecisionRecord, error) {
	out := make([]store.ShadowDecisionRecord, 0, len(f.shadows))
	for _, rec := range f.shadows {
		if !since.IsZero() && rec.CreatedAt.Before(since) {
			continue
		}
		if !until.IsZero() && rec.CreatedAt.After(until) {
			continue
		}
		out = append(out, rec)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// QueryUsageRecords serves the events of the decisions the report names, the
// way the store does.
func (f *fakeShadowStore) QueryUsageRecords(_ context.Context, q store.UsageQuery) ([]store.UsageRecord, error) {
	out := make([]store.UsageRecord, 0, len(f.usage))
	for _, ev := range f.usage {
		if len(q.DecisionIDs) > 0 {
			found := false
			for _, id := range q.DecisionIDs {
				if ev.DecisionID == id {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		out = append(out, ev)
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func shadowReportServer(t *testing.T, st *fakeShadowStore) *Server {
	t.Helper()
	cfg := testRoutingConfig()
	cfg.Routing.Mode = settings.RoutingModeShadow
	return New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st})
}

func getShadowReport(t *testing.T, srv *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/routing/shadow/report"+query, nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// The report is behind the same bearer token as the other API routes.
func TestShadowReportRequiresAuthorization(t *testing.T) {
	srv := shadowReportServer(t, &fakeShadowStore{fakeStore: &fakeStore{}})

	req := httptest.NewRequest(http.MethodGet, "/v1/routing/shadow/report", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	var body errorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, errorCodeUnauthorized, body.Error.Code)
}

// The report is read-only and answers with the readiness summary.
func TestShadowReportAnswersWithReadiness(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	st := &fakeShadowStore{
		fakeStore: &fakeStore{},
		shadows: []store.ShadowDecisionRecord{{
			ShadowID:          "shadow-dec-1",
			DecisionID:        "dec-1",
			SessionID:         "s1",
			PolicyVersion:     "routing.v1",
			ConfigFingerprint: "fingerprint",
			SuggestedAlias:    "cc-coding",
			LiveAlias:         "cc-coding",
			Status:            store.ShadowStatusOK,
			Payload:           `{"decision_id":"dec-1","policy_version":"routing.v1","selected_alias":"cc-coding"}`,
			CreatedAt:         at,
		}},
	}
	srv := shadowReportServer(t, st)

	w := getShadowReport(t, srv, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var report application.ShadowReport
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
	assert.Equal(t, application.ShadowReadinessInsufficientData, report.Readiness.Status)
	assert.Equal(t, 1, report.Totals.Evaluations)
	assert.Equal(t, 1, report.Totals.Uncorrelated, "an evaluation without an observed request was correlated")
	assert.NotEmpty(t, report.Readiness.Gates, "the report does not name its gates")
}

// A window bound that cannot be read is a request error, not a report.
func TestShadowReportRejectsAnUnreadableWindow(t *testing.T) {
	srv := shadowReportServer(t, &fakeShadowStore{fakeStore: &fakeStore{}})

	w := getShadowReport(t, srv, "?since=yesterday")
	require.Equal(t, http.StatusBadRequest, w.Code)
	var body errorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, errorCodeInvalidRequest, body.Error.Code)
}

// A store that cannot read the shadow evaluations has no report to give.
func TestShadowReportIsUnavailableWithoutShadowStorage(t *testing.T) {
	srv := New(nil, Options{Config: testRoutingConfig(), AuthToken: testRoutingToken, Store: &fakeStore{}})

	w := getShadowReport(t, srv, "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// The report path is a known route: calling it with the wrong method is a
// method mismatch, not a missing page.
func TestShadowReportRejectsTheWrongMethod(t *testing.T) {
	srv := shadowReportServer(t, &fakeShadowStore{fakeStore: &fakeStore{}})

	req := httptest.NewRequest(http.MethodPost, "/v1/routing/shadow/report", nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
}
