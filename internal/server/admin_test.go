package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/admin"
	"github.com/gazon1/quota-router/internal/config"
)

func TestAdminRoutesRequireOperatorTokenAndLoopback(t *testing.T) {
	cfg := config.Default()
	svc, _ := admin.NewService(cfg, "")
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})
	handler := srv.Handler()

	req := httptest.NewRequest("GET", "/v1/admin/config", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	req = httptest.NewRequest("GET", "/v1/admin/config", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	req = httptest.NewRequest("GET", "/v1/admin/config", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer operator-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	req = httptest.NewRequest("GET", "/v1/admin/config", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	req.Header.Set("Authorization", "Bearer operator-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	req = httptest.NewRequest("GET", "/admin", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAdminRollbackRequiresExpectedRevision(t *testing.T) {
	cfg := config.Default()
	svc, _ := admin.NewService(cfg, "")
	srv := New(nil, Options{Admin: svc})
	handler := srv.Handler()

	req := httptest.NewRequest("POST", "/v1/admin/config/rollback", strings.NewReader(`{"revision":0}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "expected_revision is required")
}

func TestAdminMutationsRequireExpectedRevision(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	svc, err := admin.NewService(cfg, t.TempDir()+"/operator.json")
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc})

	for _, tc := range []struct {
		name, path, body string
	}{
		{"apply", "/v1/admin/config/apply", `{"providers":{"p":false}}`},
		{"provider", "/v1/admin/providers/p", `{"enabled":false}`},
		{"model", "/v1/admin/models/m", `{"enabled":false}`},
		{"rollback", "/v1/admin/config/rollback", `{"revision":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodPost
			if strings.HasPrefix(tc.path, "/v1/admin/providers/") || strings.HasPrefix(tc.path, "/v1/admin/models/") {
				method = http.MethodPatch
			}
			req := httptest.NewRequest(method, tc.path, strings.NewReader(tc.body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "expected_revision is required")
		})
	}
}

func TestAdminServiceIsTheSingleConfigSourceForServerConsumers(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	path := t.TempDir() + "/operator.json"
	first, err := admin.NewService(cfg, path)
	require.NoError(t, err)
	_, err = first.SetProvider("p", false, 0)
	require.NoError(t, err)
	svc, err := admin.NewService(cfg, path)
	require.NoError(t, err)

	srv := New(nil, Options{Admin: svc, Config: cfg})
	assert.False(t, srv.cfg.Providers["p"].IsEnabled(), "the server must use the admin service's effective config")
	assert.False(t, srv.selector.Catalogue.ProviderEnabled("p"), "the selector must see the same provider state")
}
