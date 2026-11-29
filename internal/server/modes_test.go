package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// The effective mode is part of the status a consumer reads: it says whether
// the controller routes automatically, without asking the configuration.
func TestStatusReportsTheRoutingMode(t *testing.T) {
	cfg := testRoutingConfig()
	cfg.Routing.Mode = settings.RoutingModeShadow
	st := &fakeStore{
		snaps:       []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health:      []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{"commandcode": time.Now().UTC()},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st})

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp statusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, string(settings.RoutingModeShadow), resp.RoutingMode)
}

// A deployment that never named a mode reports the safe one.
func TestStatusReportsTheSafeModeWhenNoneIsConfigured(t *testing.T) {
	cfg := testRoutingConfig()
	cfg.Routing.Mode = ""
	st := &fakeStore{
		snaps:       []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health:      []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{"commandcode": time.Now().UTC()},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st})

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+testRoutingToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp statusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, string(settings.RoutingModeManual), resp.RoutingMode)
}

// A refused override answers with the existing no-route status and carries
// the machine-readable reason of the refusal.
func TestSelectOverrideRefusalCarriesTheStableCodes(t *testing.T) {
	cfg := testRoutingConfig()
	st := &fakeStore{
		snaps:       []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health:      []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{"commandcode": time.Now().UTC(), "minimax": time.Now().UTC()},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	w := postSelect(t, srv, testRoutingToken, `{"version":1,"session_id":"sess-1","capabilities":{},"override":{"provider":"minimax","model_alias":"not-a-model"}}`)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	var resp struct {
		Decision routing.Decision `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	d := resp.Decision
	assert.True(t, d.OverrideRequested)
	assert.True(t, d.OverrideRejected)
	assert.False(t, d.OverrideApplied)
	assert.Equal(t, routing.ReasonOverrideTargetUnknown, d.OverrideReasonCode)
	assert.Equal(t, routing.ReasonOverrideTargetUnknown, d.NoRouteReasonCode)
	assert.Empty(t, d.SelectedAlias)
}

// Manual mode answers a request without an explicit route with the no-route
// result and its stable code.
func TestSelectInManualModeRefusesWithoutAnExplicitRoute(t *testing.T) {
	cfg := testRoutingConfig()
	cfg.Routing.Mode = settings.RoutingModeManual
	st := &fakeStore{
		snaps:       []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health:      []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{"commandcode": time.Now().UTC(), "minimax": time.Now().UTC()},
	}
	srv := New(nil, Options{Config: cfg, AuthToken: testRoutingToken, Store: st, Decisions: st})

	w := postSelect(t, srv, testRoutingToken, `{"version":1,"session_id":"sess-1","capabilities":{}}`)
	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())

	var resp struct {
		Decision routing.Decision `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, routing.ReasonManualModeNoRoute, resp.Decision.NoRouteReasonCode)
	assert.Equal(t, string(settings.RoutingModeManual), resp.Decision.RoutingMode)
}
