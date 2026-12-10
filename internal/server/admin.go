package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gazon1/quota-router/internal/admin"
)

const maxAdminBody = 64 << 10

type adminPatchRequest struct {
	Mode              *string         `json:"mode"`
	LowQuotaThreshold *float64        `json:"low_quota_threshold"`
	ReserveFraction   *float64        `json:"reserve_fraction"`
	Models            map[string]bool `json:"models"`
	Providers         map[string]bool `json:"providers"`
	ExpectedRevision  *int            `json:"expected_revision"`
}

type adminProviderPatchRequest struct {
	Enabled          bool `json:"enabled"`
	ExpectedRevision *int `json:"expected_revision"`
}

type adminModelPatchRequest struct {
	Enabled          bool `json:"enabled"`
	ExpectedRevision *int `json:"expected_revision"`
}

func (s *Server) handleAdminLiteLLMIntegration(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, s.admin.LiteLLMIntegration())
}

func (s *Server) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	resp, err := s.admin.Effective()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to read effective config", true)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

type adminRollbackRequest struct {
	Revision         int  `json:"revision"`
	ExpectedRevision *int `json:"expected_revision"`
}

func (s *Server) handleAdminConfigRollback(w http.ResponseWriter, r *http.Request) {
	var req adminRollbackRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	if req.ExpectedRevision == nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "expected_revision is required", false)
		return
	}
	resp, err := s.admin.Rollback(req.Revision, *req.ExpectedRevision)
	if err != nil {
		s.writeAdminMutationError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminConfigSchema(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, s.admin.Schema())
}

func (s *Server) handleAdminConfigValidate(w http.ResponseWriter, r *http.Request) {
	var req adminPatchRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	resp, err := s.admin.Validate(adminPatchToOperator(req))
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to validate config", true)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminConfigPreview(w http.ResponseWriter, r *http.Request) {
	var req adminPatchRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	resp, err := s.admin.Preview(adminPatchToOperator(req))
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to preview config", true)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminConfigApply(w http.ResponseWriter, r *http.Request) {
	var req adminPatchRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	if req.ExpectedRevision == nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "expected_revision is required", false)
		return
	}
	expected := *req.ExpectedRevision
	resp, err := s.admin.Apply(adminPatchToOperator(req), expected)
	if err != nil {
		s.writeAdminMutationError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminProviders(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.admin.Effective()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to read providers", true)
		return
	}
	out := map[string]admin.ProviderResponse{}
	for id, p := range cfg.Config.Providers {
		out[id] = admin.ProviderResponse{ID: id, Enabled: p.Enabled}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminProviderPatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req adminProviderPatchRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	if req.ExpectedRevision == nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "expected_revision is required", false)
		return
	}
	expected := *req.ExpectedRevision
	resp, err := s.admin.SetProvider(id, req.Enabled, expected)
	if err != nil {
		s.writeAdminMutationError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.admin.Effective()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to read models", true)
		return
	}
	out := map[string]admin.ModelResponse{}
	for id, m := range cfg.Config.LiteLLM.ModelAliases {
		out[id] = admin.ModelResponse{ID: id, Enabled: m.Enabled}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminModelPatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req adminModelPatchRequest
	if !s.decodeAdminBody(w, r, &req) {
		return
	}
	if req.ExpectedRevision == nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "expected_revision is required", false)
		return
	}
	expected := *req.ExpectedRevision
	resp, err := s.admin.SetModel(id, req.Enabled, expected)
	if err != nil {
		s.writeAdminMutationError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, s.admin.Audit())
}

func adminPatchToOperator(req adminPatchRequest) admin.OperatorConfig {
	patch := admin.OperatorConfig{}
	if req.Mode != nil {
		patch.Mode = req.Mode
	}
	if req.LowQuotaThreshold != nil {
		patch.LowQuotaThreshold = req.LowQuotaThreshold
	}
	if req.ReserveFraction != nil {
		patch.ReserveFraction = req.ReserveFraction
	}
	if req.Models != nil {
		patch.Models = req.Models
	}
	if req.Providers != nil {
		patch.Providers = req.Providers
	}
	return patch
}

func (s *Server) decodeAdminBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: "+err.Error(), false)
		return false
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: unexpected content after JSON object", false)
		return false
	}
	return true
}

func isRevisionConflict(err error) bool {
	return errors.Is(err, admin.ErrRevisionConflict)
}

// writeAdminMutationError maps the store's closed error classes to HTTP
// statuses: a stale precondition is a conflict, a refused mutation because no
// durable path exists is unavailable, and anything else is an invalid request.
func (s *Server) writeAdminMutationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case isRevisionConflict(err):
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, err.Error(), false)
	case errors.Is(err, admin.ErrPersistenceRequired):
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, err.Error(), false)
	case errors.Is(err, admin.ErrPersistenceFailed):
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to persist operator config", false)
	default:
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), false)
	}
}
