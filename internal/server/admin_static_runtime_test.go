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

func TestAdminStaticAndRuntimeConfig(t *testing.T) {
	cfg := config.Default()
	svc := admin.NewService(cfg, "")
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})
	handler := srv.Handler()

	req := httptest.NewRequest("GET", "/admin/runtime-config", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"token":"operator-secret"`)

	req = httptest.NewRequest("GET", "/admin/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `<div id="root">`)

	req = httptest.NewRequest("GET", "/admin/assets/index-Dey6GTz7.js", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestAdminProviderPatchRequiresExpectedRevision(t *testing.T) {
	cfg := config.Default()
	svc := admin.NewService(cfg, "")
	srv := New(nil, Options{Admin: svc})
	handler := srv.Handler()

	req := httptest.NewRequest("PATCH", "/v1/admin/providers/p", strings.NewReader(`{"enabled":false}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "expected_revision is required")
}

func TestAdminApplyAndModelPatchRequireExpectedRevision(t *testing.T) {
	cfg := config.Default()
	svc := admin.NewService(cfg, "")
	srv := New(nil, Options{Admin: svc})
	handler := srv.Handler()

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{"POST", "/v1/admin/config/apply", `{}`},
		{"PATCH", "/v1/admin/models/m", `{"enabled":false}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "expected_revision is required")
	}
}
