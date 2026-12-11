// Package quota_decision embeds the quota-router request-scoped enforcement hook
// directly in the Bifrost HTTP gateway. It is built into the gateway binary; no
// dynamic .so plugin is loaded.
package quota_decision

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	PluginName            = "quota-decision"
	defaultDecisionHeader = "x-quota-decision-id"
	defaultSessionHeader  = "x-quota-session-id"
	defaultTimeout        = 5 * time.Second
	// maxTimeout bounds every timeout of the plugin. A configured timeout is
	// the bound of a network call the gateway makes on behalf of a request, so
	// it stays a small number of seconds: a larger one would hold the request
	// open without a reason.
	maxTimeout = 5 * time.Minute
	// maxUsageDelivery is the bound of the whole delivery of one usage event,
	// retries included. It is a constant, so the wait of the callback does not
	// grow with the number of the attempts or with the configured timeout.
	maxUsageDelivery = 30 * time.Second
	// minDecisionVersion is the lowest decision-document version this hook
	// understands for the state version. The Controller publishes the state
	// version as the monotonic id of the routing decision, so the supported
	// range is "a positive id that fits in int32".
	minDecisionVersion = 1
	maxDecisionVersion = math.MaxInt32
	// supportedDecisionDocumentVersion is the schema version of the decision
	// document this hook understands. A document with any other schema version
	// is refused: its fields are not necessarily the ones this hook reads, and
	// a half-understood decision is worse than a refused one.
	supportedDecisionDocumentVersion = 1
	maxDecisionTTL                   = 24 * time.Hour
)

type Config struct {
	ControllerURL   string  `json:"controller_url"`
	ControllerToken string  `json:"controller_token"`
	ProviderPrefix  string  `json:"provider_prefix"`
	DecisionHeader  string  `json:"decision_header"`
	SessionHeader   string  `json:"session_header"`
	TimeoutSeconds  float64 `json:"timeout_seconds"`
	// UsageDeliveryTimeoutSeconds is the budget of the whole delivery of one
	// usage event, the retries included. The attempts share this budget, so
	// the wait of the callback does not grow with the number of the attempts.
	UsageDeliveryTimeoutSeconds    float64 `json:"usage_delivery_timeout_seconds"`
	UsageURL                       string  `json:"usage_url"`
	UsageToken                     string  `json:"usage_token"`
	AllowUnauthenticatedController bool    `json:"allow_unauthenticated_controller"`
	AllowUnauthenticatedUsage      bool    `json:"allow_unauthenticated_usage"`
}

type decisionDoc struct {
	DocumentVersion  int       `json:"document_version"`
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id"`
	SessionID        string    `json:"session_id"`
}

type resolved struct {
	provider   schemas.ModelProvider
	model      string
	decisionID string
	sessionID  string
	// requestID is the identity of the request for the usage report. It is
	// fixed when the decision is resolved, so every attempt of the same
	// request carries the same identity.
	requestID string
	started   time.Time
	err       *schemas.BifrostError
}

type resolvedKey struct{}
type usageStateKey struct{}
type usageDeliveryKey struct{}

type usageState struct {
	mu        sync.Mutex
	delivered map[int]bool
	failed    map[int]bool
	inflight  map[int]bool
}

// usageStateMu guards the creation of the per-request usage state.
var usageStateMu sync.Mutex

type usageDelivery struct {
	Delivered bool
	Terminal  bool
}

type Plugin struct {
	cfg    Config
	client *http.Client
	// clock is the source of the current time. It is a field so that the
	// freshness boundary can be tested exactly instead of approximately.
	clock func() time.Time
	// usageClient is the client of the usage delivery. It never follows a
	// redirect: a redirect is a failed delivery, not a delivery to the place
	// the redirect points at.
	usageClient *http.Client
	usageOnce   sync.Once
}

func resolveSecret(name, value string) (string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "env.") {
		return value, nil
	}
	envName := strings.TrimPrefix(value, "env.")
	resolved := strings.TrimSpace(os.Getenv(envName))
	if resolved == "" {
		return "", fmt.Errorf("%s references empty or missing environment variable %s", name, envName)
	}
	return resolved, nil
}

func Init(raw any) (schemas.BasePlugin, error) {
	cfg := Config{
		ControllerURL:  "http://127.0.0.1:8080",
		ProviderPrefix: "commandcode-account-",
		DecisionHeader: defaultDecisionHeader,
		SessionHeader:  defaultSessionHeader,
		TimeoutSeconds: defaultTimeout.Seconds(),
	}
	if raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("marshal quota-decision config: %w", err)
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return nil, fmt.Errorf("parse quota-decision config: %w", err)
		}
	}
	cfg.ControllerURL = strings.TrimRight(strings.TrimSpace(cfg.ControllerURL), "/")
	cfg.ProviderPrefix = strings.TrimSpace(cfg.ProviderPrefix)
	cfg.DecisionHeader = strings.ToLower(strings.TrimSpace(cfg.DecisionHeader))
	cfg.SessionHeader = strings.ToLower(strings.TrimSpace(cfg.SessionHeader))
	if cfg.ControllerURL == "" {
		return nil, fmt.Errorf("controller_url is required")
	}
	if cfg.ProviderPrefix == "" {
		return nil, fmt.Errorf("provider_prefix is required")
	}
	if cfg.DecisionHeader == "" {
		cfg.DecisionHeader = defaultDecisionHeader
	}
	if cfg.SessionHeader == "" {
		cfg.SessionHeader = defaultSessionHeader
	}
	// A timeout that is not a finite number, or one that is larger than the
	// bound, is a configuration error: it is not silently repaired, because a
	// repaired timeout is not the timeout the operator asked for.
	if math.IsNaN(cfg.TimeoutSeconds) || math.IsInf(cfg.TimeoutSeconds, 0) {
		return nil, fmt.Errorf("timeout_seconds is not a finite number")
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeout.Seconds()
	}
	if cfg.TimeoutSeconds > maxTimeout.Seconds() {
		return nil, fmt.Errorf("timeout_seconds must not exceed %v", maxTimeout)
	}
	// The budget of a usage delivery is the bound of the whole delivery of one
	// event, the retries included. It is bounded like the timeout of a call,
	// because it holds the callback of the request.
	if math.IsNaN(cfg.UsageDeliveryTimeoutSeconds) || math.IsInf(cfg.UsageDeliveryTimeoutSeconds, 0) {
		return nil, fmt.Errorf("usage_delivery_timeout_seconds is not a finite number")
	}
	if cfg.UsageDeliveryTimeoutSeconds <= 0 {
		cfg.UsageDeliveryTimeoutSeconds = maxUsageDelivery.Seconds()
	}
	if cfg.UsageDeliveryTimeoutSeconds > maxTimeout.Seconds() {
		return nil, fmt.Errorf("usage_delivery_timeout_seconds must not exceed %v", maxTimeout)
	}
	// The timeout becomes a duration, and a duration of zero is no timeout at
	// all: a client without a timeout waits for the peer forever. A value that
	// rounds down to zero is therefore refused instead of disabling the bound.
	timeout := time.Duration(cfg.TimeoutSeconds * float64(time.Second))
	if timeout <= 0 {
		return nil, fmt.Errorf("timeout_seconds is below the resolution of a duration")
	}
	var err error
	if cfg.ControllerToken, err = resolveSecret("controller_token", cfg.ControllerToken); err != nil {
		return nil, err
	}
	if cfg.UsageToken, err = resolveSecret("usage_token", cfg.UsageToken); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.ControllerToken) == "" && !cfg.AllowUnauthenticatedController {
		return nil, fmt.Errorf("controller_token is required unless allow_unauthenticated_controller is true")
	}
	if cfg.UsageURL != "" && strings.TrimSpace(cfg.UsageToken) == "" && !cfg.AllowUnauthenticatedUsage {
		return nil, fmt.Errorf("usage_token is required unless allow_unauthenticated_usage is true")
	}
	return &Plugin{
		cfg: cfg,
		client: &http.Client{
			Timeout: timeout,
			// A redirect is not the Controller: the lookup stays on the
			// configured host instead of following a Location header.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (p *Plugin) GetName() string { return PluginName }
func (p *Plugin) Cleanup() error  { return nil }

func (p *Plugin) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

func (p *Plugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	decisionID := strings.TrimSpace(headers[p.cfg.DecisionHeader])
	sessionID := strings.TrimSpace(headers[p.cfg.SessionHeader])
	if decisionID == "" || sessionID == "" {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny("missing quota decision identity")})
		return nil
	}

	doc, err := p.fetch(ctx, decisionID, sessionID)
	if err != nil {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(err.Error())})
		return nil
	}
	provider, model, err := parseDeployment(doc.ChosenDeployment)
	if err != nil {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(err.Error())})
		return nil
	}
	if !strings.HasPrefix(string(provider), p.cfg.ProviderPrefix) {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(fmt.Sprintf("decision provider %q is outside the managed provider prefix", provider))})
		return nil
	}

	ctx.SetValue(resolvedKey{}, &resolved{
		provider: provider, model: model, decisionID: decisionID, sessionID: sessionID,
		requestID: requestIdentity(ctx, decisionID), started: time.Now(),
	})
	req.SetProvider(provider)
	req.SetModel(model)
	req.SetFallbacks(nil)
	return nil
}

func (p *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if n, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); n > 0 {
		return req, shortCircuit("fallback after dispatch is not allowed"), nil
	}
	if n, _ := ctx.Value(schemas.BifrostContextKeyNumberOfRetries).(int); n > 0 {
		return req, shortCircuit("retry after dispatch is not allowed"), nil
	}
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil {
		return req, shortCircuit("quota decision was not resolved"), nil
	}
	if v.err != nil {
		return req, &schemas.LLMPluginShortCircuit{Error: v.err}, nil
	}
	provider, model, fallbacks := req.GetRequestFields()
	if provider != v.provider || model != v.model || len(fallbacks) != 0 {
		return req, shortCircuit("request is not bound to the Go decision"), nil
	}
	return req, nil, nil
}

func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.reportUsage(ctx, resp, bifrostErr)
	return resp, bifrostErr, nil
}

func (p *Plugin) fetch(ctx *schemas.BifrostContext, id, session string) (decisionDoc, error) {
	u := p.cfg.ControllerURL + "/v1/alias/decisions/" + url.PathEscape(id) + "?session_id=" + url.QueryEscape(session)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return decisionDoc{}, err
	}
	if p.cfg.ControllerToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.ControllerToken)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return decisionDoc{}, fmt.Errorf("quota decision lookup failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return decisionDoc{}, fmt.Errorf("quota decision lookup returned %d", resp.StatusCode)
	}

	var doc decisionDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&doc); err != nil {
		return decisionDoc{}, fmt.Errorf("invalid quota decision: %w", err)
	}
	if doc.DecisionID != id || doc.SessionID != session {
		return decisionDoc{}, fmt.Errorf("quota decision identity mismatch")
	}
	if doc.DocumentVersion != supportedDecisionDocumentVersion {
		return decisionDoc{}, fmt.Errorf("quota decision document version %d is not supported", doc.DocumentVersion)
	}
	if doc.Version < minDecisionVersion || doc.Version > maxDecisionVersion {
		return decisionDoc{}, fmt.Errorf("quota decision has an unsupported state version %d", doc.Version)
	}
	now := p.now()
	// A decision stamped in the future is refused, without a skew allowance:
	// the Controller stamps the document when it issues the decision and the
	// gateway reads it a moment later, so a future stamp means the two clocks
	// disagree. The hosts must be synchronised; a decision that cannot be
	// trusted is not used.
	if doc.ObservedAt.IsZero() || doc.ObservedAt.After(now) {
		return decisionDoc{}, fmt.Errorf("quota decision timestamp is invalid")
	}
	// The TTL is bounded in seconds before it becomes a duration: a duration
	// built from an unbounded number of seconds overflows and would pass the
	// comparison below.
	if doc.MaxAgeSeconds <= 0 || int64(doc.MaxAgeSeconds) > int64(maxDecisionTTL/time.Second) {
		return decisionDoc{}, fmt.Errorf("quota decision TTL is invalid")
	}
	maxAge := time.Duration(doc.MaxAgeSeconds) * time.Second
	if now.After(doc.ObservedAt.Add(maxAge)) {
		return decisionDoc{}, fmt.Errorf("quota decision is expired")
	}
	if doc.ChosenDeployment == "" || doc.ChosenDeployment == "__no_route__" {
		return decisionDoc{}, fmt.Errorf("quota decision selected no route")
	}
	return doc, nil
}

// reportUsage sends the usage event of one provider attempt to the Controller.
//
// The delivery contract of an event is explicit:
//   - an acknowledged delivery is a 2xx answer of the usage endpoint;
//   - a retryable failure (a network error, 429 or 5xx) is retried a bounded
//     number of times with the same request id, the same attempt and the same
//     payload, so the Controller can deduplicate it;
//   - a terminal failure (a 409 conflict, any other non-2xx status, or a
//     delivery that ran out of attempts) is never reported as delivered. The
//     attempt stays unrecorded on the Controller side and the loss is written
//     to the gateway log.
//
// Not every attempt produces an event. A successful attempt that is not a
// stream and that carries no usage of the provider has nothing to account
// for, so it produces no event at all and no count is invented. A stream
// attempt stays observable even without counts, because the end of a stream
// and its interruption are information that only the event carries. A failed
// attempt stays observable for the same reason: its error class is the
// information of the event.
//
// The delivery runs on its own bounded timeout and not on the context of the
// inference, so a cancelled request still reports the usage that the provider
// already produced. The retries share one deadline, so the wait of the
// callback does not grow with the number of the attempts. The plugin does not
// keep a durable queue: the Controller stays the only owner of the quota
// truth and a lost event is a visible loss, not a silent one.
func (p *Plugin) reportUsage(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	if p.cfg.UsageURL == "" {
		return
	}
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil || v.provider == "" {
		return
	}

	streamEnd, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool)
	streaming := isStreamingRequest(ctx, resp)
	if streaming && !streamEnd && bifrostErr == nil {
		return
	}
	prompt, completion := extractUsage(resp)
	if bifrostErr == nil && !streaming && prompt == nil {
		// A successful attempt of a request that is not a stream and that the
		// provider reported without any usage has nothing to account for. The
		// event is not sent, so that the Controller does not hold a row of an
		// attempt without counts, and no count is invented.
		return
	}

	attemptNo := attempt(ctx)
	state := p.usageState(ctx)
	// The attempt is reserved under one lock before the delivery starts: two
	// concurrent callbacks for the same attempt must not both post the event.
	state.mu.Lock()
	if state.delivered[attemptNo] || state.failed[attemptNo] || state.inflight[attemptNo] {
		state.mu.Unlock()
		return
	}
	state.inflight[attemptNo] = true
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		delete(state.inflight, attemptNo)
		state.mu.Unlock()
	}()

	report := map[string]any{
		"request_id":   requestID(ctx, v),
		"attempt":      attemptNo,
		"provider":     string(v.provider),
		"model":        v.model,
		"route_source": "controller",
		"source":       "bifrost.quota_decision",
		"decision_id":  v.decisionID,
		"latency_ms":   time.Since(v.started).Milliseconds(),
	}
	if prompt != nil {
		report["input_tokens"] = *prompt
		report["input_provenance"] = "provider_reported"
		report["output_tokens"] = *completion
		report["output_provenance"] = "provider_reported"
	}
	switch {
	case bifrostErr != nil && streamEnd:
		report["outcome"] = "PARTIAL_STREAM"
		report["stream_state"] = "interrupted"
	case bifrostErr != nil && errorClass(bifrostErr) == "timeout":
		report["outcome"] = "AMBIGUOUS"
		report["stream_state"] = "not_streamed"
	case bifrostErr != nil:
		report["outcome"] = "FAILED_BEFORE_FIRST_TOKEN"
		report["stream_state"] = "not_streamed"
	default:
		report["outcome"] = "SUCCESS"
		if streamEnd {
			report["stream_state"] = "complete"
		} else {
			report["stream_state"] = "not_streamed"
		}
	}
	if bifrostErr != nil {
		report["error_class"] = errorClass(bifrostErr)
	}

	delivered, terminal := p.postUsage(report)
	state.mu.Lock()
	if delivered {
		state.delivered[attemptNo] = true
	} else if terminal {
		state.failed[attemptNo] = true
	}
	state.mu.Unlock()
	if !delivered {
		// A lost report must not look like a delivered one: the attempt stays
		// unrecorded on the Controller side and the loss is visible in the
		// gateway log instead of being silently dropped.
		fmt.Fprintf(os.Stderr, "quota-decision: usage report for request_id=%s attempt=%d was not delivered (terminal=%v)\n",
			report["request_id"], attemptNo, terminal)
	}
	ctx.SetValue(usageDeliveryKey{}, usageDelivery{Delivered: delivered, Terminal: terminal})
}

func (p *Plugin) usageState(ctx *schemas.BifrostContext) *usageState {
	if state, _ := ctx.Value(usageStateKey{}).(*usageState); state != nil {
		return state
	}
	// Two concurrent callbacks for one request must end up on the same state:
	// the context lookup and the creation are one critical section, otherwise
	// each callback would own its own state and post the same event twice.
	usageStateMu.Lock()
	defer usageStateMu.Unlock()
	if state, _ := ctx.Value(usageStateKey{}).(*usageState); state != nil {
		return state
	}
	state := &usageState{delivered: map[int]bool{}, failed: map[int]bool{}, inflight: map[int]bool{}}
	ctx.SetValue(usageStateKey{}, state)
	return state
}

func isStreamingRequest(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) bool {
	if resp != nil {
		if resp.ResponsesStreamResponse != nil {
			return true
		}
		if resp.ChatResponse != nil && strings.Contains(resp.ChatResponse.Object, ".chunk") {
			return true
		}
	}
	requestType, _ := ctx.Value(schemas.BifrostContextKeyHTTPRequestType).(schemas.RequestType)
	return requestType == schemas.ChatCompletionStreamRequest || requestType == schemas.ResponsesStreamRequest
}

func extractUsage(resp *schemas.BifrostResponse) (*int, *int) {
	if resp == nil {
		return nil, nil
	}
	if resp.ChatResponse != nil && resp.ChatResponse.Usage != nil {
		input, output := resp.ChatResponse.Usage.PromptTokens, resp.ChatResponse.Usage.CompletionTokens
		return &input, &output
	}
	if resp.ResponsesResponse != nil && resp.ResponsesResponse.Usage != nil {
		input, output := resp.ResponsesResponse.Usage.InputTokens, resp.ResponsesResponse.Usage.OutputTokens
		return &input, &output
	}
	if resp.ResponsesStreamResponse != nil && resp.ResponsesStreamResponse.Response != nil && resp.ResponsesStreamResponse.Response.Usage != nil {
		input, output := resp.ResponsesStreamResponse.Response.Usage.InputTokens, resp.ResponsesStreamResponse.Response.Usage.OutputTokens
		return &input, &output
	}
	return nil, nil
}

func (p *Plugin) postUsage(report map[string]any) (delivered bool, terminal bool) {
	body, err := json.Marshal(report)
	if err != nil {
		return false, true
	}
	const attempts = 3
	// The whole delivery has one deadline: the retries share the budget of the
	// delivery instead of getting the timeout of a call each, so the callback
	// never waits for the attempts times the configured timeout.
	budget := maxUsageDelivery
	if p.cfg.UsageDeliveryTimeoutSeconds > 0 {
		budget = time.Duration(p.cfg.UsageDeliveryTimeoutSeconds * float64(time.Second))
	}
	deadline, stop := context.WithTimeout(context.Background(), budget)
	defer stop()
	for i := 0; i < attempts; i++ {
		usageCtx, cancel := context.WithTimeout(deadline, p.timeout())
		req, err := http.NewRequestWithContext(usageCtx, http.MethodPost, p.cfg.UsageURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			return false, true
		}
		req.Header.Set("Content-Type", "application/json")
		if p.cfg.UsageToken != "" {
			req.Header.Set("Authorization", "Bearer "+p.cfg.UsageToken)
		}
		resp, err := p.usageHTTPClient().Do(req)
		if err != nil {
			cancel()
			if i+1 < attempts {
				if !sleep(deadline, time.Duration(i+1)*50*time.Millisecond) {
					return false, true
				}
				continue
			}
			return false, true
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		cancel()
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return true, false
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			if i+1 < attempts {
				if !sleep(deadline, time.Duration(i+1)*50*time.Millisecond) {
					return false, true
				}
				continue
			}
			return false, true
		}
		return false, true
	}
	return false, true
}

// sleep waits for the backoff of a retry, but not past the deadline of the
// delivery: the callback returns when the delivery is over, not later.
func sleep(deadline context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-deadline.Done():
		return false
	}
}

// usageHTTPClient returns the client of the usage delivery. It is a copy
// of the plugin client that refuses to follow redirects, so a 3xx answer of
// the usage endpoint stays a failed delivery.
func (p *Plugin) usageHTTPClient() *http.Client {
	p.usageOnce.Do(func() {
		clone := *p.client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		p.usageClient = &clone
	})
	return p.usageClient
}

func (p *Plugin) timeout() time.Duration {
	return time.Duration(p.cfg.TimeoutSeconds * float64(time.Second))
}

// requestIdentity is the identity of the request: the one Bifrost supplies, or
// a generated one that is fixed for the lifetime of the request. The fallback
// is not regenerated per attempt: the Controller correlates the attempts of
// one request by their identity.
func requestIdentity(ctx *schemas.BifrostContext, decisionID string) string {
	if id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string); id != "" {
		return id
	}
	return fmt.Sprintf("%s-%s", decisionID, randomToken())
}

// randomToken is the collision resistant part of a generated request
// identity. Two concurrent requests of the same decision must not share it.
func randomToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// The random source of the operating system is unavailable: the
		// timestamp is the last resort. The identity stays unique in practice
		// and the failure is visible in the identity itself.
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(buf[:])
}

func requestID(ctx *schemas.BifrostContext, v *resolved) string {
	if id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string); id != "" {
		return id
	}
	return v.requestID
}

func attempt(ctx *schemas.BifrostContext) int {
	n, _ := ctx.Value(schemas.BifrostContextKeyNumberOfRetries).(int)
	return n + 1
}

func errorClass(err *schemas.BifrostError) string {
	switch {
	case err.StatusCode != nil && *err.StatusCode == http.StatusTooManyRequests:
		return "rate_limited"
	case err.StatusCode != nil && (*err.StatusCode == http.StatusUnauthorized || *err.StatusCode == http.StatusForbidden):
		return "auth"
	case err.StatusCode != nil && *err.StatusCode == http.StatusGatewayTimeout:
		return "timeout"
	case err.StatusCode != nil && *err.StatusCode >= 500:
		return "provider_error"
	case err.Type != nil && strings.Contains(strings.ToLower(*err.Type), "connection"):
		return "network"
	default:
		return "unknown"
	}
}

func parseDeployment(v string) (schemas.ModelProvider, string, error) {
	provider, model, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" {
		return "", "", fmt.Errorf("quota decision has an invalid deployment identity")
	}
	return schemas.ModelProvider(provider), model, nil
}

func deny(msg string) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: true,
		Type:           strPtr("quota_decision_rejected"),
		StatusCode:     intPtr(http.StatusForbidden),
		AllowFallbacks: boolPtr(false),
		Error:          &schemas.ErrorField{Message: msg},
	}
}

func shortCircuit(msg string) *schemas.LLMPluginShortCircuit {
	return &schemas.LLMPluginShortCircuit{Error: deny(msg)}
}

func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }
