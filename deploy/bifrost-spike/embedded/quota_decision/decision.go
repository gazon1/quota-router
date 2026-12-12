package quota_decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// controllerFailure carries the HTTP status the gateway should answer with.
type controllerFailure struct {
	statusCode int
	message    string
}
func (e controllerFailure) Error() string { return e.message }

const (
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

// decisionDoc is the document the Controller publishes for a decision.
type decisionDoc struct {
	DocumentVersion  int       `json:"document_version"`
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id"`
	SessionID        string    `json:"session_id"`
}

// consumeDoc is the answer of the Controller to a consumption request. It
// carries the authoritative selection: the gateway dispatches to the
// deployment the Controller consumed, not to a newer mapping of the alias.
type consumeDoc struct {
	DecisionID         string `json:"decision_id"`
	SessionID          string `json:"session_id"`
	Consumed           bool   `json:"consumed"`
	SelectedAlias      string `json:"selected_alias"`
	SelectedProvider   string `json:"selected_provider"`
	SelectedDeployment string `json:"selected_deployment"`
}

// ambiguousConsumption reports a consumption whose outcome the gateway
// cannot know: the Controller may have written the consumption before the
// answer was lost. The decision is then treated as consumed, the request is
// refused before any provider is called, and the decision is not consumed
// again: a second call with the same decision id would not prove what
// happened to the first one.
type ambiguousConsumption struct{ err error }

func (e ambiguousConsumption) Error() string { return e.err.Error() }

// consume consumes the decision of one request.
//
// The Controller owns the consumption record, so exactly one caller of many
// wins the decision: the losers learn it from the conflict answer and fail
// closed before any provider is called. The answer of the winner carries the
// deployment the request must be dispatched to.
//
// The call is made once. It is never retried: a lost answer is ambiguous, and
// a repeated consumption with the same decision id cannot resolve the
// ambiguity - it can only burn the decision of another dispatch.
func (p *Plugin) consume(ctx *schemas.BifrostContext, id, session string) (consumeDoc, error) {
	u := p.cfg.ControllerURL + "/v1/alias/decisions/" + url.PathEscape(id) + "/consume"
	body, err := json.Marshal(map[string]string{"session_id": session})
	if err != nil {
		return consumeDoc{}, fmt.Errorf("quota decision consumption cannot be built: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return consumeDoc{}, fmt.Errorf("quota decision consumption cannot be sent: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.ControllerToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.ControllerToken)
	}
	// A body that cannot be replayed is a body that is never replayed: the
	// transport of the standard library does not resend a request it cannot
	// prove was not sent, so the consumption is made exactly once.
	req.GetBody = nil
	resp, err := p.client.Do(req)
	if err != nil {
		return consumeDoc{}, controllerFailure{statusCode: http.StatusServiceUnavailable, message: "quota decision consumption is ambiguous: " + err.Error()}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusConflict:
		// The decision was consumed already, is stale or is not consumable.
		// The answer is definitive: the decision is not usable, ever.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return consumeDoc{}, fmt.Errorf("quota decision was consumed already or is not consumable")
	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return consumeDoc{}, fmt.Errorf("quota decision is unknown for this session")
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return consumeDoc{}, fmt.Errorf("quota decision consumption was refused with %d", resp.StatusCode)
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return consumeDoc{}, controllerFailure{statusCode: http.StatusServiceUnavailable, message: fmt.Sprintf("quota decision consumption is ambiguous: the controller answered %d", resp.StatusCode)}
	}

	var doc consumeDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&doc); err != nil {
		return consumeDoc{}, controllerFailure{statusCode: http.StatusServiceUnavailable, message: "quota decision consumption is ambiguous: " + err.Error()}
	}
	if doc.DecisionID != id || doc.SessionID != session {
		return consumeDoc{}, fmt.Errorf("quota decision consumption identity mismatch")
	}
	if !doc.Consumed {
		return consumeDoc{}, fmt.Errorf("quota decision was not consumed")
	}
	if doc.SelectedDeployment == "" || doc.SelectedDeployment == "__no_route__" {
		return consumeDoc{}, fmt.Errorf("quota decision selected no route")
	}
	return doc, nil
}

// fetch reads the decision document of the Controller and refuses everything
// it cannot trust: a document of another version, a document of another
// identity, a document of the future and an expired one. The Controller is
// the only owner of the routing decision, so the gateway reads it and never
// guesses it.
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
		return decisionDoc{}, controllerFailure{statusCode: http.StatusServiceUnavailable, message: "quota decision lookup failed: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		status := resp.StatusCode
		if status < 400 || status >= 600 {
			status = http.StatusServiceUnavailable
		}
		if status == http.StatusOK {
			status = http.StatusServiceUnavailable
		}
		return decisionDoc{}, controllerFailure{statusCode: status, message: fmt.Sprintf("quota decision lookup returned %d", resp.StatusCode)}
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

// parseDeployment reads the deployment a decision selected. The deployment is
// the provider instance and the model of the request: one instance for one
// key, so the key never has to be chosen by the gateway.
func parseDeployment(v string) (schemas.ModelProvider, string, error) {
	provider, model, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" {
		return "", "", fmt.Errorf("quota decision has an invalid deployment identity")
	}
	return schemas.ModelProvider(provider), model, nil
}

// deny refuses a request with the error the gateway answers it with.
func deny(msg string) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: true,
		Type:           strPtr("quota_decision_rejected"),
		StatusCode:     intPtr(http.StatusForbidden),
		AllowFallbacks: boolPtr(false),
		Error:          &schemas.ErrorField{Message: msg},
	}
}

// shortCircuit refuses a request before it reaches a provider.
func shortCircuit(msg string) *schemas.LLMPluginShortCircuit {
	return &schemas.LLMPluginShortCircuit{Error: deny(msg)}
}

func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }


// admissionResponse is the typed answer of the Go admission endpoint.
type admissionResponse struct {
	Admitted bool   `json:"admitted"`
	Reason   string `json:"reason"`
	Scope    string `json:"scope"`
	ResetAt  string `json:"reset_at"`
}

// admissionFailure carries the HTTP status the gateway should answer with.
type admissionFailure struct {
	statusCode int
	message    string
}

func (e admissionFailure) Error() string { return e.message }

// admit charges one attempt against the Go-owned daily request budget before
// the upstream call. The canonical identity is resolved by Go from the
// stored decision; the gateway only sends the attempt identity it generated.
func (p *Plugin) admit(ctx *schemas.BifrostContext, decisionID, sessionID, attemptID string) error {
	u := p.cfg.ControllerURL + "/v1/alias/decisions/" + url.PathEscape(decisionID) + "/admit"
	body, err := json.Marshal(map[string]string{"session_id": sessionID, "attempt_id": attemptID})
	if err != nil {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission cannot be built: " + err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission cannot be sent: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.ControllerToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.ControllerToken)
	}
	req.GetBody = nil
	resp, err := p.client.Do(req)
	if err != nil {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission is ambiguous: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var doc admissionResponse
		_ = json.Unmarshal(data, &doc)
		msg := "daily request budget exhausted"
		if doc.Reason != "" {
			msg += ": " + doc.Reason
		}
		if doc.Scope != "" {
			msg += " (" + doc.Scope + ")"
		}
		if doc.ResetAt != "" {
			msg += ", reset at " + doc.ResetAt
		}
		return admissionFailure{statusCode: http.StatusTooManyRequests, message: msg}
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		status := resp.StatusCode
		if status < 400 || status >= 600 {
			status = http.StatusServiceUnavailable
		}
		return admissionFailure{statusCode: status, message: fmt.Sprintf("budget admission was refused with %d", resp.StatusCode)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10+1))
	if err != nil {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission response is invalid: " + err.Error()}
	}
	if len(data) > 64<<10 {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission response is too large"}
	}
	var doc admissionResponse
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission response is invalid: " + err.Error()}
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission response has trailing data"}
	}
	if !doc.Admitted {
		return admissionFailure{statusCode: http.StatusServiceUnavailable, message: "budget admission was not granted"}
	}
	return nil
}

// denyStatus refuses a request with the given HTTP status.
func denyStatus(msg string, status int) *schemas.BifrostError {
	if status == 0 {
		status = http.StatusForbidden
	}
	return &schemas.BifrostError{
		IsBifrostError: true,
		Type:           strPtr("quota_decision_rejected"),
		StatusCode:     intPtr(status),
		AllowFallbacks: boolPtr(false),
		Error:          &schemas.ErrorField{Message: msg},
	}
}
