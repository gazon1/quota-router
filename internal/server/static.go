package server

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed static
var staticFS embed.FS

// handleStatic serves the built operator UI from the same origin.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/admin") {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/admin")
	}
	if r.URL.Path == "/" {
		r.URL.Path = "/static/"
	} else if !strings.HasPrefix(r.URL.Path, "/static") {
		r.URL.Path = "/static" + r.URL.Path
	}
	http.StripPrefix("/", http.FileServer(http.FS(staticFS))).ServeHTTP(w, r)
}

// handleAdminRuntimeConfig returns the operator token at runtime. The UI
// fetches it once and injects it into its API client; the token is never
// part of the JavaScript bundle.
func (s *Server) handleAdminRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, struct {
		Token string `json:"token"`
	}{Token: s.adminToken})
}
