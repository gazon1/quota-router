package server

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed static
var staticFS embed.FS

func staticSubFS() (fs.FS, error) {
	return fs.Sub(staticFS, "static")
}

// handleStatic serves the built operator UI from the same origin.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	r.URL.Path = strings.TrimPrefix(r.URL.Path, "/admin")
	if r.URL.Path == "" {
		r.URL.Path = "/"
	}
	sub, err := staticSubFS()
	if err != nil {
		http.Error(w, "internal static filesystem error", http.StatusInternalServerError)
		return
	}
	// The UI uses a browser history router under /admin. A request that names
	// no embedded file is a client-side route, so serve the index document
	// rather than a 404 on refresh.
	if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
		r.URL.Path = path.Join(r.URL.Path, "index.html")
	}
	if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/assets/") {
		if _, err := fs.Stat(sub, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
			r.URL.Path = "/"
		}
	}
	http.FileServer(http.FS(sub)).ServeHTTP(w, r)
}

// handleAdminRuntimeConfig tells the UI whether an operator token is required.
// It never returns the token: the operator enters it at runtime and the UI
// keeps it only in memory for the page session, so the secret is neither in
// the JavaScript bundle nor readable by any other local process.
func (s *Server) handleAdminRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, struct {
		TokenRequired bool `json:"token_required"`
	}{TokenRequired: s.adminToken != ""})
}
