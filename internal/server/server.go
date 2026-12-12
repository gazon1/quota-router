package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"

	"crypto/subtle"
	"time"

	"github.com/gazon1/quota-router/internal/admin"
	"github.com/gazon1/quota-router/internal/application"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/budget"
)

// DecisionStore persists routing decisions for audit.
type DecisionStore interface {
	SaveRoutingDecision(ctx context.Context, r store.RoutingDecisionRecord) error
	LatestRoutingDecisions(ctx context.Context, limit int) ([]store.RoutingDecisionRecord, error)
}

// DecisionReader is the request-scoped handoff read: a decision id is only
// usable with the session that owns it.
type DecisionReader interface {
	RoutingDecisionForSession(ctx context.Context, decisionID, sessionID string) (store.RoutingDecisionRecord, bool, error)
}

// DecisionConsumer is the durable single-winner consumption of a decision.
// The gateway cannot keep that promise in its own memory: a restarted gateway
// forgets every claim, and two replicas keep two independent lists. The
// controller owns the record, so exactly one caller consumes a decision.
type DecisionConsumer interface {
	ConsumeRoutingDecision(ctx context.Context, decisionID, sessionID string, maxAge time.Duration) (store.DecisionConsumption, error)
	RoutingDecisionConsumption(ctx context.Context, decisionID string) (store.DecisionConsumption, bool, error)
	ClaimRoutingDecisionAdmission(ctx context.Context, decisionID, attemptID string) (bool, error)
}

// UsageReader reads bounded request-attempt history. store.Store implements it.
// Pagination is part of the contract: a reader must be able to return one
// bounded page and say whether a further page exists.
type UsageReader interface {
	QueryUsagePage(ctx context.Context, q store.UsageQuery) (store.UsagePage, error)
}

// StateStore reads the latest persisted poll cycle per provider — snapshot, health
// and freshness anchor — plus the session-to-route pins. Affinity lives here rather
// than behind a second seam because it is routing state the selection path reads
// and writes, like quota.
type StateStore interface {
	// PollCycles returns the latest poll cycle per provider — snapshot, health
	// and freshness anchor — read in one transaction, for callers that read
	// several providers at once. Same zero value as an absent cycle: readers fail
	// closed on it.
	PollCycles(ctx context.Context) (map[string]store.PollCycle, error)
	BudgetCounts(ctx context.Context, period budget.Period) (store.BudgetCounts, error)
	SessionAffinity(ctx context.Context, sessionID string) (store.SessionAffinity, bool, error)
	SaveSessionAffinity(ctx context.Context, a store.SessionAffinity) error
	DeleteSessionAffinity(ctx context.Context, sessionID string) error
}

// ShadowStore reads what the shadow report is made of: the persisted shadow
// evaluations and the request/outcome events of the routes that were used.
type ShadowStore interface {
	ShadowDecisions(ctx context.Context, since, until time.Time, limit int) ([]store.ShadowDecisionRecord, error)
	QueryUsageRecords(ctx context.Context, q store.UsageQuery) ([]store.UsageRecord, error)
}

// Server wires HTTP routes and handlers.
type Server struct {
	log       *slog.Logger
	mux       *http.ServeMux
	cfg       config.Config
	selector  routing.Selector
	store     StateStore
	decisions DecisionStore
	// decisionReader serves the request-scoped alias handoff. It is optional:
	// without it the per-decision endpoint returns 503.
	decisionReader DecisionReader
	// decisionConsumer serves the durable consumption of a decision. It is
	// optional: without it the consume endpoint returns 503.
	decisionConsumer DecisionConsumer
	// budgetService is the Go-owned daily request budget authority. It is
	// optional: without it the admission endpoint returns 503.
	budgetService *budget.Service
	usage            UsageSink
	usageReader      UsageReader
	admin            *admin.Service
	adminToken       string
	routes           *application.RouteService
	// metrics receives the operational events. Nil records nothing.
	metrics MetricsObserver
	// shadowReport builds the bounded shadow comparison report. It is nil when
	// the store cannot read the shadow evaluations.
	shadowReport *application.ShadowReportService
	// token is the bearer token the API routes require. Empty disables them:
	// the health route stays open, every other route refuses.
	token string
	// aliasPublisher is the in-memory publisher for /v1/alias/state (opt-in).
	aliasPublisher *aliasstate.Publisher
}

// MetricsObserver receives the operational events the server records. It is
// optional: a nil observer records nothing, and no request path depends on it.
type MetricsObserver interface {
	application.Observer
	// UsageReport receives one stored usage report.
	UsageReport(rec store.UsageRecord)
}

// Options carries what the routes read. A nil Usage or an empty Token leaves
// the usage route registered but refusing every report. Nil Store/Decisions
// leave the routing, status and session release routes registered but
// returning 503: affinity is routing state, so the store that holds it also
// ends route use. A nil Metrics leaves the observer unset. AliasPublisher is optional.
type Options struct {
	Usage          UsageSink
	UsageReader    UsageReader
	AuthToken      string
	Admin          *admin.Service
	AdminToken     string
	Config         config.Config
	AdminPath      string
	Store          StateStore
	Decisions      DecisionStore
	Metrics        MetricsObserver
	AliasPublisher  *aliasstate.Publisher
	BudgetService   *budget.Service
}

// New creates a server with registered routes.
func New(log *slog.Logger, opts Options) *Server {
	if log == nil {
		log = slog.Default()
	}
	cfg := opts.Config
	if opts.Config.Polling.Interval == 0 && len(opts.Config.LiteLLM.ModelAliases) == 0 && len(opts.Config.Routing.Providers) == 0 {
		cfg = config.Default()
	}
	// Build the management service before the selector and route service: the
	// persisted operator overlay must be applied to the configuration every
	// runtime consumer sees, not only to the admin endpoints.
	var adminService *admin.Service
	if opts.Admin != nil {
		adminService = opts.Admin
	} else if opts.AdminPath != "" {
		svc, err := admin.NewService(cfg, opts.AdminPath)
		if err != nil {
			log.Error("operator config load failed; management routes disabled", "error", err)
		} else {
			adminService = svc
		}
	}
	if adminService != nil {
		cfg = adminService.Config()
	}
	s := &Server{
		log:         log,
		mux:         http.NewServeMux(),
		cfg:         cfg,
		selector:    routing.Selector{Catalogue: cfg.Catalogue()},
		usage:       opts.Usage,
		usageReader: opts.UsageReader,
		token:       opts.AuthToken,
		adminToken:  opts.AdminToken,
		admin:       adminService,
	}
	s.store = opts.Store
	s.decisions = opts.Decisions
	if s.decisions == nil {
		if ds, ok := opts.Store.(DecisionStore); ok {
			s.decisions = ds
		}
	}
	if dr, ok := opts.Decisions.(DecisionReader); ok {
		s.decisionReader = dr
	} else if dr, ok := opts.Store.(DecisionReader); ok {
		s.decisionReader = dr
	}
	if dc, ok := opts.Decisions.(DecisionConsumer); ok {
		s.decisionConsumer = dc
	} else if dc, ok := opts.Store.(DecisionConsumer); ok {
		s.decisionConsumer = dc
	}
	var (
		state    application.StateReader
		affinity application.AffinityStore
	)
	if s.store != nil {
		state = s.store
		affinity = s.store
	}
	s.routes = application.NewRouteService(s.cfg, s.selector, state, affinity, s.decisions).WithLogger(log)
	if oc, ok := opts.Store.(application.RouteOutcomeCommitter); ok {
		s.routes.WithRouteOutcome(oc)
	}
	if ps, ok := opts.Store.(application.PerformanceStore); ok {
		s.routes.WithPerformance(ps)
	}
	if opts.Metrics != nil {
		s.metrics = opts.Metrics
		s.routes.SetObserver(s.metrics)
	}
	if opts.AliasPublisher != nil {
		s.aliasPublisher = opts.AliasPublisher
		s.routes.SetAliasPublisher(opts.AliasPublisher)
	}
	s.budgetService = opts.BudgetService
	if ss, ok := opts.Store.(ShadowStore); ok {
		s.shadowReport = application.NewShadowReportService(cfg, ss, ss).WithWriterStats(s.routes)
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/alias/state", s.handleAliasState)
	s.mux.HandleFunc("GET /v1/alias/decisions/{id}", s.handleAliasDecision)
	s.mux.HandleFunc("POST /v1/alias/decisions/{id}/consume", s.handleAliasDecisionConsume)
	s.mux.HandleFunc("POST /v1/alias/decisions/{id}/admit", s.handleAliasDecisionAdmit)
	s.mux.HandleFunc("GET /v1/status", s.handleStatus)
	s.mux.HandleFunc("POST /v1/route", s.handleSelect)
	s.mux.HandleFunc("POST /v1/routing/select", s.handleSelect)
	s.mux.HandleFunc("GET /v1/routing/decisions", s.handleDecisions)
	s.mux.HandleFunc("GET /v1/routing/shadow/report", s.handleShadowReport)
	s.mux.HandleFunc("POST /v1/usage", s.handleUsage)
	s.mux.HandleFunc("GET /v1/usage", s.handleUsageList)
	s.mux.HandleFunc("POST /v1/sessions/{id}/release", s.handleRelease)
	if s.admin != nil {
		s.mux.Handle("GET /admin", http.HandlerFunc(s.handleStatic))
		s.mux.Handle("GET /admin/", http.HandlerFunc(s.handleStatic))
		s.mux.Handle("GET /admin/assets/", http.HandlerFunc(s.handleStatic))
		s.mux.HandleFunc("GET /admin/runtime-config", s.handleAdminRuntimeConfig)
		s.mux.HandleFunc("GET /v1/admin/config", s.handleAdminConfig)
		s.mux.HandleFunc("POST /v1/admin/config/rollback", s.handleAdminConfigRollback)
		s.mux.HandleFunc("GET /v1/admin/config/schema", s.handleAdminConfigSchema)
		s.mux.HandleFunc("GET /v1/admin/integrations/litellm", s.handleAdminLiteLLMIntegration)
		s.mux.HandleFunc("POST /v1/admin/config/validate", s.handleAdminConfigValidate)
		s.mux.HandleFunc("POST /v1/admin/config/preview", s.handleAdminConfigPreview)
		s.mux.HandleFunc("POST /v1/admin/config/apply", s.handleAdminConfigApply)
		s.mux.HandleFunc("GET /v1/admin/providers", s.handleAdminProviders)
		s.mux.HandleFunc("PATCH /v1/admin/providers/{id}", s.handleAdminProviderPatch)
		s.mux.HandleFunc("GET /v1/admin/models", s.handleAdminModels)
		s.mux.HandleFunc("PATCH /v1/admin/models/{id}", s.handleAdminModelPatch)
		s.mux.HandleFunc("GET /v1/admin/audit", s.handleAdminAudit)
	}
	// Catch-all answers requests no registered route owns, so the mux's own
	// not-found and method-not-allowed replies flow through the same error
	// envelope as every handler-level error.
	s.mux.HandleFunc("/", s.handleFallback)
	return s
}

// Handler returns the root HTTP handler. It wraps the mux with the per-request
// correlation id so every response can name the request that produced it.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestIDHeader)
		if len(id) > maxRequestID {
			id = newRequestID()
		}
		if id == "" {
			id = newRequestID()
		}
		r = r.WithContext(context.WithValue(r.Context(), requestIDContextKey{}, id))
		if (strings.HasPrefix(r.URL.Path, "/v1/admin") || strings.HasPrefix(r.URL.Path, "/admin")) && !loopbackRequest(r) {
			s.writeError(w, r, http.StatusForbidden, "forbidden", "management routes require loopback access", false)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/admin") && !s.adminAccess(r) {
			s.writeError(w, r, http.StatusForbidden, "forbidden", "admin routes require an operator token", false)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

// adminAccess enforces the management API's boundaries: loopback by
// default, and an operator token when one is configured. Without a
// configured token, loopback access is sufficient.
func (s *Server) adminAccess(r *http.Request) bool {
	if s.adminToken == "" {
		return true
	}
	if !loopbackRequest(r) {
		return false
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(h[len(prefix):])), []byte(s.adminToken)) == 1
}

func loopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Close releases what the server owns: the shadow writer behind the route use
// case. It waits for the queued shadow evaluations to be written, so it must
// be called before the store closes.
func (s *Server) Close() {
	s.routes.Close()
}

type healthResponse struct {
	Status string `json:"status"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.log.Error("encode response", "error", err)
	}
}

// Error codes of the one stable error envelope. Handlers pick the code from the
// condition they detected and the status from the mapping, so a client can branch
// on either without parsing prose.
const (
	errorCodeInvalidRequest   = "invalid_request"
	errorCodeValidation       = "validation_failed"
	errorCodeUnauthorized     = "unauthorized"
	errorCodeNotFound         = "not_found"
	errorCodeConflict         = "conflict"
	errorCodeRateLimited      = "rate_limited"
	errorCodeUnavailable      = "unavailable"
	errorCodeInternal         = "internal_error"
	errorCodePayloadTooLarge  = "payload_too_large"
	errorCodeMethodNotAllowed = "method_not_allowed"
)

// errorDetail is one stable error object: machine-readable code, safe message,
// per-request correlation id and a retryable flag where the condition allows a
// well-behaved retry. No credential, raw provider body or internal detail rides
// along — the message is written by the handler, never echoed from an error that
// could carry provider content.
type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	Retryable bool   `json:"retryable"`
}

// errorResponse is the single error shape every controller endpoint returns.
type errorResponse struct {
	Error errorDetail `json:"error"`
}

// writeError writes one stable error response. The status follows the documented
// mapping; the code names the condition and Retryable says whether the caller
// may retry the same request safely.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string, retryable bool) {
	s.writeJSON(w, status, errorResponse{Error: errorDetail{
		Code:      code,
		Message:   msg,
		RequestID: requestID(r.Context()),
		Retryable: retryable,
	}})
}

// The correlation id of a request: the bounded caller-supplied value when a
// trusted proxy forwarded one, otherwise a fresh per-request id.
type requestIDContextKey struct{}

const (
	requestIDHeader = "X-Request-Id"
	maxRequestID    = 128
)

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func requestID(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

const maxSelectBody = 64 << 10

// maxSessionIDLength bounds a session identifier before it becomes a storage key
// and an error message.
const maxSessionIDLength = 256

type selectResponse struct {
	Decision routing.Decision `json:"decision"`
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSelectBody)
	var req routing.RouteRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if isMaxBytesError(err) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, errorCodePayloadTooLarge, "routing request body too large", false)
			return
		}
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: "+err.Error(), false)
		return
	}
	// The decoded value must be the whole body: a second JSON value or trailing
	// content is an invalid request, not content to silently skip.
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if isMaxBytesError(err) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, errorCodePayloadTooLarge, "routing request body too large", false)
			return
		}
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: unexpected content after JSON object", false)
		return
	}
	if err := req.Validate(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "invalid routing request: "+err.Error(), false)
		return
	}

	decision, err := s.routes.Route(r.Context(), req)
	if err != nil {
		s.log.ErrorContext(r.Context(), "route session", "error", err, "session_id", req.SessionID)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, err.Error(), true)
		return
	}

	status := http.StatusOK
	if decision.SelectedAlias == "" {
		status = http.StatusConflict
	}
	s.writeJSON(w, status, selectResponse{Decision: decision})
}

func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.decisions == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	records, err := s.decisions.LatestRoutingDecisions(r.Context(), 50)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list routing decisions", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to read decisions", false)
		return
	}
	type item struct {
		DecisionID       string          `json:"decision_id"`
		PolicyVersion    string          `json:"policy_version"`
		SessionID        string          `json:"session_id"`
		SelectedAlias    string          `json:"selected_alias,omitempty"`
		SelectedProvider string          `json:"selected_provider,omitempty"`
		CreatedAt        time.Time       `json:"created_at"`
		Decision         json.RawMessage `json:"decision"`
	}
	out := make([]item, 0, len(records))
	for _, rec := range records {
		out = append(out, item{
			DecisionID:       rec.DecisionID,
			PolicyVersion:    rec.PolicyVersion,
			SessionID:        rec.SessionID,
			SelectedAlias:    rec.SelectedAlias,
			SelectedProvider: rec.SelectedProvider,
			CreatedAt:        rec.CreatedAt,
			Decision:         json.RawMessage(rec.Payload),
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"decisions": out})
}

// Status reads the latest quota and provider health observations. It is the
// read-side companion of the selector: the same freshness bound decides what a
// consumer may act on, so status never disagrees with a routing decision.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.store == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "status state unavailable", true)
		return
	}
	cycles, err := s.store.PollCycles(r.Context())
	if err != nil {
		s.log.ErrorContext(r.Context(), "read status cycles", "error", err)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "status state unavailable", true)
		return
	}
	s.writeJSON(w, http.StatusOK, statusResponse{
		RoutingMode: string(s.cfg.Routing.Mode.OrDefault()),
		// The opt-in list is part of the status: an operator has to be able to
		// see that a provider is routed with an unknown subscription quota
		// because they said so, and not because the controller decided to.
		UnknownQuotaOptIn: s.cfg.Routing.UnknownQuotaOptIn,
		Providers:         s.statusProviders(cycles),
		Models:            s.statusModels(),
	})
}

// statusModels lists the catalogue, sorted by alias, so the payload is stable
// from one read to the next.
func (s *Server) statusModels() []statusModel {
	aliases := settings.SortedAliases(s.selector.Catalogue.ModelAliases)
	out := make([]statusModel, 0, len(aliases))
	for _, alias := range aliases {
		model := s.selector.Catalogue.ModelAliases[alias]
		out = append(out, statusModel{
			Alias:    alias,
			Provider: model.Provider(),
			Model:    model.Model,
		})
	}
	return out
}

// statusResponse is the GET /v1/status payload: the effective routing mode and
// one entry per provider the controller knows about, with the quota and health
// state a consumer may act on.
type statusResponse struct {
	// RoutingMode is the effective routing mode of the controller. It is the
	// mode the configuration says, resolved to the safe default when the
	// setting is absent, so a consumer never has to guess whether automatic
	// routing is on.
	RoutingMode string `json:"routing_mode"`
	// UnknownQuotaOptIn lists the providers and models the operator opted in to
	// routing with an unknown subscription quota. It is empty unless the
	// operator configured it, and it never means those providers have quota.
	UnknownQuotaOptIn []string         `json:"unknown_quota_opt_in,omitempty"`
	Providers         []statusProvider `json:"providers"`
	// Models is the catalogue: the routing alias and the model id the proxy
	// serves under that name. A consumer that must know which model a route
	// reaches reads it here instead of guessing from the alias - an operator
	// who must not spend a paid model's quota needs the model, not the name.
	Models []statusModel `json:"models,omitempty"`
}

// statusModel is one catalogue entry: the routing alias, the provider behind
// it and the model id the proxy serves under that alias.
type statusModel struct {
	Alias    string `json:"alias"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// statusProvider is the status of one provider: its subscription quota and its
// health, each omitted when no observation exists yet.
type statusProvider struct {
	Provider string        `json:"provider"`
	Quota    *statusQuota  `json:"quota,omitempty"`
	Health   *statusHealth `json:"health,omitempty"`
}

// statusQuota is the actionable quota state: the derived state plus the reason
// when it is unknown, the source and freshness of the observation, and the
// windows it was derived from.
type statusQuota struct {
	State         string         `json:"state"`
	UnknownReason string         `json:"unknown_reason,omitempty"`
	Source        string         `json:"source"`
	ObservedAt    string         `json:"observed_at"`
	Confidence    string         `json:"confidence"`
	Windows       []statusWindow `json:"windows,omitempty"`
}

// statusWindow is one quota window in the status payload. The field names follow
// the wire contract, not the internal Go names.
type statusWindow struct {
	Window    string   `json:"window"`
	Limit     *float64 `json:"limit,omitempty"`
	Used      *float64 `json:"used,omitempty"`
	Remaining *float64 `json:"remaining,omitempty"`
	ResetAt   string   `json:"reset_at,omitempty"`
}

// statusHealth is the provider reachability state and its closed reason.
type statusHealth struct {
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	CooldownUntil string `json:"cooldown_until,omitempty"`
	ObservedAt    string `json:"observed_at"`
}

// statusProviders builds the status rows. Observed providers come first in the
// map iteration order of the cycles; the union with configured catalogue providers
// keeps a freshly started controller from reporting an empty status before its
// first poll. The per-provider quota is judged at now against the freshness bound
// anchored to the last poll attempt, so a row that was fresh when written reads
// as stale once polling has not run within the bound.
func (s *Server) statusProviders(cycles map[string]store.PollCycle) []statusProvider {
	byQuota := make(map[string]store.QuotaSnapshot, len(cycles))
	byHealth := make(map[string]store.HealthRecord, len(cycles))
	names := make([]string, 0, len(cycles))
	seen := make(map[string]bool, len(cycles))
	add := func(n string) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		names = append(names, n)
	}
	for provider, c := range cycles {
		byQuota[provider] = c.Snapshot
		byHealth[provider] = c.Health
		add(provider)
	}
	for _, m := range s.selector.Catalogue.ModelAliases {
		add(m.Provider())
	}
	sort.Strings(names)

	out := make([]statusProvider, 0, len(names))
	now := time.Now().UTC()
	bound := staleAfter(s.cfg.Polling.Interval)
	for _, n := range names {
		p := statusProvider{Provider: n}
		if snap, ok := byQuota[n]; ok {
			q := application.QuotaAt(snap, cycles[n].AttemptAt, now, bound, s.cfg.Routing.LowQuotaThreshold)
			state, reason := q.StateAt(now, bound)
			p.Quota = &statusQuota{
				State:         string(state),
				UnknownReason: string(reason),
				Source:        q.Source,
				ObservedAt:    q.ObservedAt.UTC().Format(time.RFC3339Nano),
				Confidence:    string(q.Confidence),
				Windows:       statusWindows(q.Windows),
			}
		}
		if h, ok := byHealth[n]; ok {
			ps := application.ProviderStateFromStore(h)
			health := ps.Health
			// Status reads apply the same freshness rule as the selector: an
			// observation that is absent, dated in the future or older than
			// the bound is not actionable, so the provider must not be
			// reported healthy.
			if quota.ClassifyHealth(ps.ObservedAt, now, bound) != quota.HealthFresh {
				health = quota.HealthUnknown
			}
			cooldown := ""
			if !ps.CooldownUntil.IsZero() {
				cooldown = ps.CooldownUntil.UTC().Format(time.RFC3339Nano)
			}
			p.Health = &statusHealth{
				State:         string(health),
				Reason:        string(ps.Reason()),
				CooldownUntil: cooldown,
				ObservedAt:    ps.ObservedAt.UTC().Format(time.RFC3339Nano),
			}
		}
		out = append(out, p)
	}
	return out
}

func statusWindows(ws []quota.Window) []statusWindow {
	out := make([]statusWindow, 0, len(ws))
	for _, w := range ws {
		sw := statusWindow{Window: w.Name}
		if w.Limit != nil {
			sw.Limit = w.Limit
		}
		if w.Used != nil {
			sw.Used = w.Used
		}
		if w.Remaining != nil {
			sw.Remaining = w.Remaining
		}
		if !w.ResetsAt.IsZero() {
			sw.ResetAt = w.ResetsAt.UTC().Format(time.RFC3339Nano)
		}
		out = append(out, sw)
	}
	return out
}

func staleAfter(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 90 * time.Second
	}
	return 3 * interval
}

// Session release ends one agent session's route use: the pin is deleted, so the
// next decision for that session starts from the normal candidate set. Deleting
// an absent pin is not an error, which is what makes a repeat release safe. It
// never touches quota or health state, and it reports whether a pin was actually
// there, because "released" and "nothing to release" are different answers.
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.store == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "session release store unavailable", true)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "session_id must not be empty", false)
		return
	}
	if len(id) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "session_id must be at most 256 bytes", false)
		return
	}

	pin, released, err := s.routes.Release(r.Context(), id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "release session", "error", err, "session_id", id)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "session release could not be completed", true)
		return
	}
	resp := map[string]string{"status": "released"}
	if released {
		// Naming the route that was released is what lets a caller tell which of
		// its sessions actually moved; it is not a credential or a prompt.
		resp["released_alias"] = pin.Alias
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// handleShadowReport returns the bounded shadow comparison report.
//
// The report is read-only: it reads the persisted shadow evaluations and the
// observed events, and writes nothing. The window is bounded by the caller
// (since/until) and by the report itself; a report never reads the whole
// table.
func (s *Server) handleShadowReport(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.shadowReport == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "shadow report unavailable", true)
		return
	}
	req, err := shadowReportRequest(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), false)
		return
	}
	report, err := s.shadowReport.Report(r.Context(), req)
	if err != nil {
		s.log.ErrorContext(r.Context(), "build shadow report", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to build the shadow report", false)
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

// shadowReportRequest reads the observation window from the query. Both bounds
// are optional: an unset since means the default window, an unset until means
// now. The bounds are UTC.
func shadowReportRequest(r *http.Request) (application.ShadowReportRequest, error) {
	var req application.ShadowReportRequest
	query := r.URL.Query()
	since, err := shadowReportBound(query.Get("since"))
	if err != nil {
		return req, fmt.Errorf("since must be an RFC3339 timestamp: %w", err)
	}
	until, err := shadowReportBound(query.Get("until"))
	if err != nil {
		return req, fmt.Errorf("until must be an RFC3339 timestamp: %w", err)
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return req, errors.New("since must not be after until")
	}
	req.Since = since
	req.Until = until
	return req, nil
}

// shadowReportBound parses one window bound. An empty bound is open.
func shadowReportBound(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// handleAliasState returns the latest published alias decision doc (HTTP handoff for LiteLLM plugin).
// This is opt-in: when no publisher is attached, returns 503.
//
// It requires the bearer token like every API route except /health. The
// endpoint carries the chosen deployment, session and decision ids and reason
// codes, and the server listens on all interfaces by default, so "no token
// configured" is not the same as "trusted network". A token-less deployment
// keeps the endpoint refused, exactly as it refuses the other API routes.
func (s *Server) handleAliasState(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	if s.aliasPublisher == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "alias state publisher unavailable", true)
		return
	}
	doc := s.aliasPublisher.Get()
	if doc == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "no alias state published", true)
		return
	}
	s.writeJSON(w, http.StatusOK, doc)
}

// handleAliasDecision returns the one decision named by the request and only
// when it belongs to the session named in the query. The plugin uses this
// endpoint on the request path; /v1/alias/state remains diagnostic only.
func (s *Server) handleAliasDecision(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	decisionID := strings.TrimSpace(r.PathValue("id"))
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if decisionID == "" || sessionID == "" {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "decision_id and session_id are required", false)
		return
	}
	if len(decisionID) > maxSessionIDLength || len(sessionID) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "decision_id and session_id must be at most 256 bytes", false)
		return
	}
	if s.decisionReader == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	rec, ok, err := s.decisionReader.RoutingDecisionForSession(r.Context(), decisionID, sessionID)
	if err != nil {
		s.log.ErrorContext(r.Context(), "read alias decision", "error", err, "decision_id", decisionID, "session_id", sessionID)
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to read decision", false)
		return
	}
	if !ok {
		s.writeError(w, r, http.StatusNotFound, errorCodeNotFound, "decision not found for this session", false)
		return
	}

	chosen := rec.SelectedDeployment
	if chosen == "" {
		if rec.SelectedAlias != "" {
			s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision has no deployment identity", false)
			return
		}
		chosen = "__no_route__"
	}
	maxAge := int(staleAfter(s.cfg.Polling.Interval).Seconds())
	if maxAge <= 0 {
		maxAge = 600
	}
	if rec.ID <= 0 {
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "stored decision has no id", false)
		return
	}
	s.writeJSON(w, http.StatusOK, aliasstate.DecisionDoc{
		DocumentVersion:  aliasstate.DecisionDocumentVersion,
		Version:          int(rec.ID),
		ObservedAt:       rec.CreatedAt,
		MaxAgeSeconds:    maxAge,
		ChosenDeployment: chosen,
		DecisionID:       rec.DecisionID,
		SessionID:        rec.SessionID,
		SelectedReason:   rec.SelectedReasonCode,
	})
}

// maxConsumeBody bounds the body of a consumption request. The body carries
// one session identifier, so anything larger is not a request the controller
// needs to read.
const maxConsumeBody = 4096

// aliasConsumeRequest is the body of a consumption request: the session that
// presents the decision.
type aliasConsumeRequest struct {
	SessionID string `json:"session_id"`
}

// aliasConsumeResponse proves that the caller won the single consumption of
// the decision and names the deployment it must dispatch to.
type aliasConsumeResponse struct {
	DecisionID         string `json:"decision_id"`
	SessionID          string `json:"session_id"`
	Consumed           bool   `json:"consumed"`
	SelectedAlias      string `json:"selected_alias"`
	SelectedProvider   string `json:"selected_provider"`
	SelectedDeployment string `json:"selected_deployment"`
}

// handleAliasDecisionConsume consumes one decision for one request and
// reports the route the decision names.
//
// The decision is consumed in the controller database, so exactly one caller
// of many wins: the losers learn it from the conflict answer and fail closed
// before any provider is called. The answer is the authoritative selection —
// the gateway dispatches to the deployment the controller consumed, not to a
// newer catalogue mapping of the alias.
//
// A refusal is a definitive answer: the decision is unknown, belongs to
// another session, was consumed already or is stale. A failure of the
// controller itself is not: the consumption may have been written before the
// answer was lost, so the caller must treat the decision as potentially
// consumed and fail closed without an upstream call.
func (s *Server) handleAliasDecisionConsume(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	decisionID := strings.TrimSpace(r.PathValue("id"))
	if decisionID == "" || len(decisionID) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "decision_id must be at most 256 bytes", false)
		return
	}
	if s.decisionConsumer == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxConsumeBody)
	var req aliasConsumeRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if isMaxBytesError(err) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, errorCodePayloadTooLarge, "consume request body too large", false)
			return
		}
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: "+err.Error(), false)
		return
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: unexpected content after JSON object", false)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "session_id is required", false)
		return
	}
	if len(sessionID) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "session_id must be at most 256 bytes", false)
		return
	}

	// The freshness window is the one the read of the decision hands to the
	// gateway, so both ends of the contract agree on it to the second.
	maxAge := int(staleAfter(s.cfg.Polling.Interval).Seconds())
	if maxAge <= 0 {
		maxAge = 600
	}
	consumption, err := s.decisionConsumer.ConsumeRoutingDecision(r.Context(), decisionID, sessionID, time.Duration(maxAge)*time.Second)
	switch {
	case errors.Is(err, store.ErrDecisionNotFound):
		s.writeError(w, r, http.StatusNotFound, errorCodeNotFound, "decision not found for this session", false)
		return
	case errors.Is(err, store.ErrDecisionConsumed):
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision already consumed", false)
		return
	case errors.Is(err, store.ErrDecisionStale):
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision is stale", false)
		return
	case errors.Is(err, store.ErrDecisionNoDeployment):
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision has no deployment identity", false)
		return
	case err != nil:
		s.log.ErrorContext(r.Context(), "consume alias decision", "error", err, "decision_id", decisionID, "session_id", sessionID)
		s.writeError(w, r, http.StatusInternalServerError, errorCodeInternal, "failed to consume decision", false)
		return
	}

	s.writeJSON(w, http.StatusOK, aliasConsumeResponse{
		DecisionID:         consumption.DecisionID,
		SessionID:          consumption.SessionID,
		Consumed:           true,
		SelectedAlias:      consumption.SelectedAlias,
		SelectedProvider:   consumption.SelectedProvider,
		SelectedDeployment: consumption.SelectedDeployment,
	})
}

// aliasAdmitRequest is the body of an admission request: the session that owns
// the decision and the opaque attempt identity the gateway generated.
type aliasAdmitRequest struct {
	SessionID string `json:"session_id"`
	AttemptID string `json:"attempt_id"`
}

// handleAliasDecisionAdmit admits one attempt against the Go-owned daily
// request budget before any upstream dispatch. The canonical provider and
// model come from the stored decision, never from the caller.
func (s *Server) handleAliasDecisionAdmit(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeError(w, r, http.StatusUnauthorized, errorCodeUnauthorized, "invalid or missing bearer token", false)
		return
	}
	decisionID := strings.TrimSpace(r.PathValue("id"))
	if decisionID == "" || len(decisionID) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "decision_id must be at most 256 bytes", false)
		return
	}
	if s.budgetService == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "budget service unavailable", true)
		return
	}
	if s.decisionReader == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxConsumeBody)
	var req aliasAdmitRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if isMaxBytesError(err) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, errorCodePayloadTooLarge, "admit request body too large", false)
			return
		}
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: "+err.Error(), false)
		return
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body: unexpected content after JSON object", false)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	attemptID := strings.TrimSpace(req.AttemptID)
	if sessionID == "" {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "session_id is required", false)
		return
	}
	if attemptID == "" {
		s.writeError(w, r, http.StatusBadRequest, errorCodeValidation, "attempt_id is required", false)
		return
	}
	if len(sessionID) > maxSessionIDLength || len(attemptID) > maxSessionIDLength {
		s.writeError(w, r, http.StatusBadRequest, errorCodeInvalidRequest, "session_id and attempt_id must be at most 256 bytes", false)
		return
	}

	rec, ok, err := s.decisionReader.RoutingDecisionForSession(r.Context(), decisionID, sessionID)
	if err != nil {
		s.log.ErrorContext(r.Context(), "read alias decision for budget admission", "error", err, "decision_id", decisionID, "session_id", sessionID)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	if !ok {
		s.writeError(w, r, http.StatusNotFound, errorCodeNotFound, "decision not found for this session", false)
		return
	}
	if s.decisionConsumer == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	consumption, consumed, err := s.decisionConsumer.RoutingDecisionConsumption(r.Context(), decisionID)
	if err != nil {
		s.log.ErrorContext(r.Context(), "read alias decision consumption for budget admission", "error", err, "decision_id", decisionID)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	if !consumed || consumption.SessionID != sessionID {
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision was not consumed for this session", false)
		return
	}
	if time.Now().UTC().After(consumption.ExpiresAt) {
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision consumption is expired", false)
		return
	}
	claimed, err := s.decisionConsumer.ClaimRoutingDecisionAdmission(r.Context(), decisionID, attemptID)
	if err != nil {
		s.log.ErrorContext(r.Context(), "claim alias decision admission", "error", err, "decision_id", decisionID)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "decision store unavailable", true)
		return
	}
	if !claimed {
		s.writeError(w, r, http.StatusConflict, "attempt_replayed", "decision admission was already claimed", false)
		return
	}
	// SelectedDeployment is "<deployment>/<upstream model>"; the canonical
	// provider owner comes from the stored decision, not from the deployment
	// account name.
	modelPart := ""
	if idx := strings.Index(strings.TrimSpace(rec.SelectedDeployment), "/"); idx >= 0 {
		modelPart = strings.TrimSpace(rec.SelectedDeployment[idx+1:])
	}
	if strings.TrimSpace(rec.SelectedProvider) == "" || modelPart == "" {
		s.writeError(w, r, http.StatusConflict, errorCodeConflict, "decision has no deployment identity", false)
		return
	}
	provider := strings.TrimSpace(rec.SelectedProvider)
	model := modelPart

	result, err := s.budgetService.Admit(r.Context(), attemptID, settings.Identity{Provider: provider, Model: model}, time.Now())
	if err != nil {
		if errors.Is(err, store.ErrAttemptAdmitted) {
			s.writeError(w, r, http.StatusConflict, "attempt_replayed", "admission attempt was already admitted", false)
			return
		}
		s.log.ErrorContext(r.Context(), "budget admission failed", "error", err, "decision_id", decisionID, "session_id", sessionID)
		s.writeError(w, r, http.StatusServiceUnavailable, errorCodeUnavailable, "budget admission unavailable", true)
		return
	}
	reset := ""
	if !result.Period.End.IsZero() {
		reset = result.Period.End.UTC().Format(time.RFC3339)
	}
	if !result.Admitted {
		scope := "provider_model"
		if result.Reason == budget.ReasonProviderLimit {
			scope = "provider"
		}
		s.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"admitted": false,
			"reason":   result.Reason,
			"scope":    scope,
			"reset_at": reset,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"admitted": true,
		"reason":   result.Reason,
		"reset_at": reset,
	})
}

func parseDeploymentString(v string) (string, string, error) {
	provider, model, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" {
		return "", "", fmt.Errorf("invalid deployment identity")
	}
	return strings.TrimSpace(provider), strings.TrimSpace(model), nil
}



// isAliasDecisionAdmitPath reports whether path names one request-scoped decision admission.
func isAliasDecisionAdmitPath(path string) bool {
	const prefix = "/v1/alias/decisions/"
	rest := strings.TrimPrefix(path, prefix)
	if rest == path {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == "admit" && !strings.Contains(parts[0], "/")
}
// handleFallback answers requests that no registered route owns. An unknown
// path is not found; a known path called with the wrong method is a method
// mismatch. Both go through the one error envelope so the documented contract
// holds for every response, including the ones the mux would answer itself.
func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/health" || r.URL.Path == "/v1/alias/state" || isAliasDecisionPath(r.URL.Path) || isAliasDecisionConsumePath(r.URL.Path) || isAliasDecisionAdmitPath(r.URL.Path) || r.URL.Path == "/v1/status" || r.URL.Path == "/v1/route" || r.URL.Path == "/v1/routing/select" || r.URL.Path == "/v1/routing/decisions" || r.URL.Path == "/v1/routing/shadow/report" || r.URL.Path == "/v1/usage":
		s.writeError(w, r, http.StatusMethodNotAllowed, errorCodeMethodNotAllowed, "method not allowed", false)
	case isSessionReleasePath(r.URL.Path):
		s.writeError(w, r, http.StatusMethodNotAllowed, errorCodeMethodNotAllowed, "method not allowed", false)
	default:
		s.writeError(w, r, http.StatusNotFound, errorCodeNotFound, "not found", false)
	}
}

// isAliasDecisionPath reports whether path names one request-scoped decision.
func isAliasDecisionPath(path string) bool {
	const prefix = "/v1/alias/decisions/"
	id := strings.TrimPrefix(path, prefix)
	return strings.HasPrefix(path, prefix) && id != "" && !strings.Contains(id, "/")
}

// isAliasDecisionConsumePath reports whether path names the consumption of
// one request-scoped decision.
func isAliasDecisionConsumePath(path string) bool {
	const prefix = "/v1/alias/decisions/"
	const suffix = "/consume"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return id != "" && !strings.Contains(id, "/")
}

// isSessionReleasePath reports whether path names a session release resource
// of the form /v1/sessions/<id>/release.
func isSessionReleasePath(path string) bool {
	const prefix = "/v1/sessions/"
	const suffix = "/release"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return id != "" && !strings.Contains(id, "/")
}

// isMaxBytesError reports whether err is the size-limit refusal the
// net/http package returns once a body exceeds http.MaxBytesReader.
func isMaxBytesError(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}
