package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/discovery"
	"github.com/gazon1/quota-router/internal/settings"
)

// fakeDiscovery publishes a fixed snapshot, so the route is tested without a
// provider behind it.
type fakeDiscovery struct {
	snapshot discovery.Snapshot
}

func (f fakeDiscovery) Status() discovery.Snapshot { return f.snapshot }

// The listing of a provider names the models an account may call, so the
// route needs the bearer token like every other API route.
func TestDiscoveryRequiresTheToken(t *testing.T) {
	srv := New(nil, Options{AuthToken: testToken, Discovery: fakeDiscovery{}})
	req := httptest.NewRequest(http.MethodGet, "/v1/discovery", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// The route reports the published snapshot of the discovery.
func TestDiscoveryReportsTheSnapshot(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	srv := New(nil, Options{AuthToken: testToken, Discovery: fakeDiscovery{snapshot: discovery.Snapshot{
		Providers: []discovery.ProviderStatus{{
			Provider: "commandcode",
			State:    discovery.StateOK,
			Models:   []string{"stealth/glyph-cluster:free"},
			Missing:  []string{"retired-model:free"},
			// The timestamp is written in the payload, so the reader knows when
			// the listing was established.
			LastSuccessAt: &now,
		}},
	}}})
	req := httptest.NewRequest(http.MethodGet, "/v1/discovery", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var body discovery.Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Providers, 1)
	assert.Equal(t, "commandcode", body.Providers[0].Provider)
	assert.Equal(t, discovery.StateOK, body.Providers[0].State)
	assert.Equal(t, []string{"stealth/glyph-cluster:free"}, body.Providers[0].Models)
	assert.Equal(t, []string{"retired-model:free"}, body.Providers[0].Missing)
}

// A deployment without a discovery answers an empty snapshot instead of an
// error: the route exists, there is simply nothing to report yet.
func TestDiscoveryWithoutAServiceAnswersAnEmptySnapshot(t *testing.T) {
	srv := New(nil, Options{AuthToken: testToken})
	req := httptest.NewRequest(http.MethodGet, "/v1/discovery", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var body discovery.Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Empty(t, body.Providers)
}

// The payload of the route names the eligibility of the catalogue and not
// the routing eligibility: a field called "eligible" would be read as the
// answer of the routing, and the routing has its own answer (issue #232).
func TestDiscoveryNamesTheEligibilityOfTheCatalogue(t *testing.T) {
	srv := New(nil, Options{AuthToken: testToken, Discovery: fakeDiscovery{snapshot: discovery.Snapshot{
		Providers: []discovery.ProviderStatus{{
			Provider: "commandcode",
			State:    discovery.StateOK,
			Observed: []discovery.ObservedModel{{
				ModelID:              "stealth/glyph-cluster:free",
				Entitlement:          settings.EntitlementGranted,
				EntitlementConfirmed: true,
				OperatorEnabled:      true,
				CatalogueEligible:    true,
			}},
		}},
	}}})
	req := httptest.NewRequest(http.MethodGet, "/v1/discovery", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var payload struct {
		Providers []struct {
			Observed []map[string]any `json:"observed"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
	require.Len(t, payload.Providers, 1)
	require.Len(t, payload.Providers[0].Observed, 1)
	entry := payload.Providers[0].Observed[0]
	assert.NotContains(t, entry, "eligible",
		"the route names an eligibility the discovery does not decide")
	assert.Equal(t, true, entry["catalogue_eligible"],
		"the route names no eligibility of the catalogue")
	assert.Equal(t, true, entry["entitlement_confirmed"],
		"the route names no confirmation of the permission of the account")
}

// The route answers a wrong method like every other route.
func TestDiscoveryMethodNotAllowed(t *testing.T) {
	srv := New(nil, Options{AuthToken: testToken, Discovery: fakeDiscovery{}})
	req := httptest.NewRequest(http.MethodPost, "/v1/discovery", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
}
