package server

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/admin"
	"github.com/gazon1/quota-router/internal/config"
)

func TestAdminRuntimeConfigNeverReturnsTheToken(t *testing.T) {
	cfg := config.Default()
	svc, err := admin.NewService(cfg, "")
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})
	handler := srv.Handler()

	req := httptest.NewRequest("GET", "/admin/runtime-config", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"token_required":true`)
	assert.NotContains(t, rec.Body.String(), "operator-secret")
}

func TestAdminStaticServesEmbeddedIndexAndAssets(t *testing.T) {
	cfg := config.Default()
	svc, err := admin.NewService(cfg, "")
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})
	handler := srv.Handler()

	req := httptest.NewRequest("GET", "/admin", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	index := rec.Body.String()
	assert.Contains(t, index, `<div id="root">`)

	// Browser-history routes under /admin fall back to the index on refresh.
	req = httptest.NewRequest("GET", "/admin/providers", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `<div id="root">`)

	// Every asset the real build references must resolve from the same server.
	assets := regexp.MustCompile(`(?:src|href)="(/admin/assets/[^"]+)"`).FindAllStringSubmatch(index, -1)
	require.NotEmpty(t, assets, "the built index references its assets")
	for _, match := range assets {
		req := httptest.NewRequest("GET", match[1], nil)
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equalf(t, http.StatusOK, rec.Code, "asset %s", match[1])
		assert.NotEmpty(t, rec.Body.String(), "asset %s", match[1])
	}
}

func TestAdminStaticDoesNotReferenceUnservedAssets(t *testing.T) {
	sub, err := fs.Sub(staticFS, "static")
	require.NoError(t, err)
	index, err := fs.ReadFile(sub, "index.html")
	require.NoError(t, err)

	refs := regexp.MustCompile(`(?:src|href)="(/admin/assets/[^"]+)"`).FindAllStringSubmatch(string(index), -1)
	require.NotEmpty(t, refs)
	for _, match := range refs {
		path := strings.TrimPrefix(match[1], "/admin/")
		_, err := fs.ReadFile(sub, path)
		assert.NoErrorf(t, err, "index references %s, but it is not embedded", match[1])
	}
}

func TestAdminStaticBundleContainsNoEmbeddedSecret(t *testing.T) {
	sub, err := fs.Sub(staticFS, "static")
	require.NoError(t, err)
	var bundle strings.Builder
	err = fs.WalkDir(sub, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(path, ".js") {
			data, err := fs.ReadFile(sub, path)
			if err != nil {
				return err
			}
			bundle.Write(data)
		}
		return nil
	})
	require.NoError(t, err)
	assert.NotContains(t, bundle.String(), "VITE_ADMIN_TOKEN")
	// The UI must not contain a token value, read one from a build variable,
	// or persist the operator token under a browser-storage key.
	assert.NotContains(t, bundle.String(), "__ADMIN_TOKEN__")
	assert.NotContains(t, bundle.String(), "quota-router-admin-token", "the token is in-memory only")
}

func TestAdminProviderMutationRequiresRealTokenAndReturnsConflict(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	svc, err := admin.NewService(cfg, t.TempDir()+"/operator.json")
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})

	call := func(method, path, body string, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	require.Equal(t, http.StatusForbidden, call("PATCH", "/v1/admin/providers/p", `{"enabled":false,"expected_revision":0}`, "").Code)
	require.Equal(t, http.StatusForbidden, call("PATCH", "/v1/admin/providers/p", `{"enabled":false,"expected_revision":0}`, "wrong").Code)

	rec := call("PATCH", "/v1/admin/providers/p", `{"enabled":false,"expected_revision":0}`, "operator-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	conflict := call("PATCH", "/v1/admin/providers/p", `{"enabled":true,"expected_revision":0}`, "operator-secret")
	assert.Equal(t, http.StatusConflict, conflict.Code, conflict.Body.String())
}

func TestAdminProviderMutationWithoutDurablePathIsUnavailable(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	svc, err := admin.NewService(cfg, "")
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})

	req := httptest.NewRequest("PATCH", "/v1/admin/providers/p", strings.NewReader(`{"enabled":false,"expected_revision":0}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer operator-secret")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	var body errorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, errorCodeUnavailable, body.Error.Code)
}

func TestAdminPersistenceFailureIsInternalError(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	dir := t.TempDir()
	svc, err := admin.NewService(cfg, filepath.Join(dir, "operator.json"))
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc})

	require.NoError(t, os.Chmod(dir, 0o500))
	defer os.Chmod(dir, 0o700)

	req := httptest.NewRequest("PATCH", "/v1/admin/providers/p", strings.NewReader(`{"enabled":false,"expected_revision":0}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	var body errorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, errorCodeInternal, body.Error.Code)

	resp, err := svc.Effective()
	require.NoError(t, err)
	assert.Equal(t, 0, resp.DesiredRevision)
	assert.True(t, resp.Config.Providers["p"].Enabled)
}

func TestAdminEmbeddedUIEndToEndContract(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.Provider{"p": {}}
	enabled := true
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"m": {Model: "p/m", Deployment: "p/m", Enabled: &enabled, ContextLimit: 4096},
	}
	svc, err := admin.NewService(cfg, filepath.Join(t.TempDir(), "operator.json"))
	require.NoError(t, err)
	srv := New(nil, Options{Admin: svc, AdminToken: "operator-secret"})

	call := func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	index := call("GET", "/admin", "", "")
	require.Equal(t, http.StatusOK, index.Code, index.Body.String())
	assets := regexp.MustCompile(`(?:src|href)="(/admin/assets/[^"]+)"`).FindAllStringSubmatch(index.Body.String(), -1)
	require.NotEmpty(t, assets)
	for _, asset := range assets {
		rec := call("GET", asset[1], "", "")
		require.Equal(t, http.StatusOK, rec.Code, "asset %s", asset[1])
		require.NotEmpty(t, rec.Body.String())
	}

	runtime := call("GET", "/admin/runtime-config", "", "")
	require.Equal(t, http.StatusOK, runtime.Code)
	assert.JSONEq(t, `{"token_required":true}`, runtime.Body.String())
	assert.NotContains(t, runtime.Body.String(), "operator-secret")

	assert.Equal(t, http.StatusForbidden, call("GET", "/v1/admin/config", "", "").Code)
	assert.Equal(t, http.StatusForbidden, call("GET", "/v1/admin/config", "", "wrong").Code)

	var effective admin.ConfigResponse
	rec := call("GET", "/v1/admin/config", "", "operator-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &effective))
	assert.Equal(t, 0, effective.DesiredRevision)
	assert.Equal(t, 0, effective.ActiveRevision)
	assert.False(t, effective.RestartRequired)

	var providers map[string]admin.ProviderResponse
	rec = call("GET", "/v1/admin/providers", "", "operator-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &providers))
	assert.Equal(t, admin.ProviderResponse{ID: "p", Enabled: true}, providers["p"])

	var models map[string]admin.ModelResponse
	rec = call("GET", "/v1/admin/models", "", "operator-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &models))
	assert.Equal(t, admin.ModelResponse{ID: "m", Enabled: true}, models["m"])

	rec = call("PATCH", "/v1/admin/providers/p", `{"enabled":false,"expected_revision":0}`, "operator-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &effective))
	assert.Equal(t, 1, effective.DesiredRevision)
	assert.Equal(t, 0, effective.ActiveRevision)
	assert.True(t, effective.RestartRequired)
	assert.False(t, effective.Config.Providers["p"].Enabled)

	conflict := call(
		"PATCH", "/v1/admin/providers/p", `{"enabled":true,"expected_revision":0}`, "operator-secret",
	)
	assert.Equal(t, http.StatusConflict, conflict.Code)
	var conflictBody errorResponse
	require.NoError(t, json.Unmarshal(conflict.Body.Bytes(), &conflictBody))
	assert.Equal(t, errorCodeConflict, conflictBody.Error.Code)
}
