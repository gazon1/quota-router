package server

import (
	"net/http"

	"github.com/gazon1/quota-router/internal/discovery"
)

// DiscoveryReader reports the state of the model discovery. The service of the
// discovery package implements it; it is optional, and a deployment without
// one answers that the discovery is not configured.
type DiscoveryReader interface {
	// Status returns the published snapshot of the discovery.
	Status() discovery.Snapshot
}

// handleDiscovery answers GET /v1/discovery: the state of the model discovery
// of every provider that declares a listing.
//
// The route requires the bearer token like every API route except /health:
// the listing of a provider names the models an account may call, and that is
// not a public inventory.
func (s *Server) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.discovery == nil {
		s.writeJSON(w, http.StatusOK, discovery.Snapshot{Providers: []discovery.ProviderStatus{}})
		return
	}
	snapshot := s.discovery.Status()
	if snapshot.Providers == nil {
		// An empty list is written as an empty array and not as null: a
		// reader that iterates over the providers should not have to know
		// that nothing was discovered yet.
		snapshot.Providers = []discovery.ProviderStatus{}
	}
	s.writeJSON(w, http.StatusOK, snapshot)
}
