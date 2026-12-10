// Package quota_decision embeds the quota-router request-scoped enforcement hook
// directly in the Bifrost HTTP gateway. It is built into the gateway binary; no
// dynamic .so plugin is loaded.
package quota_decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	PluginName            = "quota-decision"
	defaultDecisionHeader = "x-quota-decision-id"
	defaultSessionHeader  = "x-quota-session-id"
	defaultTimeout        = 5 * time.Second
)

type Config struct {
	ControllerURL   string  `json:"controller_url"`
	ControllerToken string  `json:"controller_token"`
	ProviderPrefix  string  `json:"provider_prefix"`
	DecisionHeader  string  `json:"decision_header"`
	SessionHeader   string  `json:"session_header"`
	TimeoutSeconds  float64 `json:"timeout_seconds"`
	UsageURL        string  `json:"usage_url"`
	UsageToken      string  `json:"usage_token"`
}

type decisionDoc struct {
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
	started    time.Time
	err        *schemas.BifrostError
}

type resolvedKey struct{}
type usageReportedKey struct{}

type Plugin struct {
	cfg    Config
	client *http.Client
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
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeout.Seconds()
	}
	if strings.HasPrefix(cfg.ControllerToken, "env.") {
		cfg.ControllerToken = os.Getenv(strings.TrimPrefix(cfg.ControllerToken, "env."))
	}
	if strings.HasPrefix(cfg.UsageToken, "env.") {
		cfg.UsageToken = os.Getenv(strings.TrimPrefix(cfg.UsageToken, "env."))
	}
	return &Plugin{
		cfg:    cfg,
		client: &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds * float64(time.Second))},
	}, nil
}

func (p *Plugin) GetName() string { return PluginName }
func (p *Plugin) Cleanup() error  { return nil }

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

	ctx.SetValue(resolvedKey{}, &resolved{provider: provider, model: model, decisionID: decisionID, sessionID: sessionID, started: time.Now()})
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
	if doc.MaxAgeSeconds <= 0 || doc.ObservedAt.IsZero() ||
		time.Now().After(doc.ObservedAt.Add(time.Duration(doc.MaxAgeSeconds)*time.Second)) {
		return decisionDoc{}, fmt.Errorf("quota decision is expired")
	}
	if doc.ChosenDeployment == "" || doc.ChosenDeployment == "__no_route__" {
		return decisionDoc{}, fmt.Errorf("quota decision selected no route")
	}
	return doc, nil
}

func (p *Plugin) reportUsage(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	if p.cfg.UsageURL == "" {
		return
	}
	if reported, _ := ctx.Value(usageReportedKey{}).(bool); reported {
		return
	}
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil || v.provider == "" {
		return
	}

	streamEnd, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool)
	var prompt, completion *int
	if resp != nil && resp.ChatResponse != nil && resp.ChatResponse.Usage != nil {
		pt, ct := resp.ChatResponse.Usage.PromptTokens, resp.ChatResponse.Usage.CompletionTokens
		prompt, completion = &pt, &ct
	}
	if bifrostErr == nil && prompt == nil {
		return
	}

	report := map[string]any{
		"request_id":   requestID(ctx, v),
		"attempt":      attempt(ctx),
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
	body, err := json.Marshal(report)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.UsageURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.UsageToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.UsageToken)
	}
	ctx.SetValue(usageReportedKey{}, true)
	respHTTP, err := p.client.Do(req)
	if err != nil {
		return
	}
	defer respHTTP.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(respHTTP.Body, 4096))
}

func requestID(ctx *schemas.BifrostContext, v *resolved) string {
	if id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string); id != "" {
		return id
	}
	return fmt.Sprintf("%s-%d", v.decisionID, time.Now().UnixNano())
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
