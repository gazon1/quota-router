package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/store"
)

// The unknown-quota opt-in is part of the operator status: a provider is routed
// with an unknown subscription quota because the operator said so, and the
// status has to show that.
func TestStatusReportsTheUnknownQuotaOptIn(t *testing.T) {
	cfg := testRoutingConfig()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	st := &fakeStore{
		snaps:       []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaUnknown, 0)},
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
	assert.Equal(t, []string{"commandcode"}, resp.UnknownQuotaOptIn)
}
