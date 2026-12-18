// Package agent is the decision injector of the Bifrost path: it asks the
// controller for one request-scoped decision, reads that decision back and
// hands the request to the gateway with the identity of the decision and the
// virtual key of the deployment.
//
// It is a thin transport adapter and nothing else. It selects no route, it
// knows no quota, no key pool and no fallback: the controller owns the route
// and the gateway owns the enforcement, and a request that cannot carry a
// decision of the controller never reaches a provider.
//
// See docs/agent-integration.md.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// The headers of the identity of a decision. The gateway reads them on every
// managed request, so the injector and the gateway share one contract.
const (
	// DecisionHeader carries the decision id of the request.
	DecisionHeader = "x-qr-did"
	// SessionHeader carries the session the decision belongs to.
	SessionHeader = "x-qr-sid"
	// VirtualKeyHeader authenticates the request at the gateway.
	VirtualKeyHeader = "x-bf-vk"
	// SessionHeaderClient is the header a client may use to name its own
	// session. It is read by the injector and never forwarded: the session of
	// a decision is the identity of the request, not a header of the provider.
	SessionHeaderClient = "x-qr-session"
)

// maxBody bounds one request body of a client. A chat body that exceeds it
// is an error, not a silently truncated body.
const maxBody = 8 << 20

// controlTimeout bounds one control request of the injector: the decision is
// asked for and read back before the dispatch, and a control request that
// hangs must not hang the caller. The bound is a deadline of the request
// itself, so it covers the reading of the answer as well.
const controlTimeout = 60 * time.Second

// ErrNoDecision means the controller answered without a route for the
// request. It is a policy answer, so it is never replaced by a fallback.
var ErrNoDecision = errors.New("agent: the controller selected no route")

// ErrControllerUnavailable means the controller could not answer at all: no
// connection, or a 5xx. Nothing was routed.
var ErrControllerUnavailable = errors.New("agent: controller unavailable")

// Injector injects the decision of the controller into the requests of a
// generic OpenAI-compatible client.
type Injector struct {
	// ControllerURL is the controller root, for example http://127.0.0.1:8080.
	ControllerURL string
	// Token is the controller bearer token (QUOTA_ROUTER_AUTH__TOKEN).
	Token settings.Secret
	// GatewayURL is the root of the Bifrost gateway, for example
	// http://127.0.0.1:8081.
	GatewayURL string
	// VirtualKey is the key the inference endpoint of the gateway is
	// authenticated with. A request without it never reaches a provider.
	VirtualKey settings.Secret
	// SessionID is the session of the requests that carry no session of their
	// own. It is the session of the injector, so a client that names none
	// still gets a session-bound decision.
	SessionID string
	// HTTP is the transport both hops use. Nil means a bounded default.
	HTTP *http.Client
}

// decision is the part of the answer of the controller this injector reads.
type decision struct {
	DecisionID       string `json:"decision_id"`
	SelectedAlias    string `json:"selected_alias"`
	SelectedProvider string `json:"selected_provider"`
}

// Select asks the controller for one decision of the named alias and
// session. It is the only place a route is asked for: the controller owns the
// selection, and a refusal is a refusal, never a fallback.
func (i *Injector) Select(ctx context.Context, alias, sessionID string, capabilities routing.RequiredCapabilities) (decision, error) {
	if strings.TrimSpace(i.ControllerURL) == "" {
		return decision{}, errors.New("agent: ControllerURL is not configured")
	}
	if strings.TrimSpace(alias) == "" {
		return decision{}, errors.New("agent: the request names no model")
	}
	if strings.TrimSpace(sessionID) == "" {
		return decision{}, errors.New("agent: the session of the request is empty")
	}
	// The control request carries its own deadline: the injector asks the
	// controller for one decision and waits for it, and it never waits
	// forever for an answer it cannot use. The deadline is bound to the
	// request itself, so it covers the reading of the answer as well.
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	body, err := json.Marshal(routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    sessionID,
		Capabilities: &capabilities,
		// The alias of the client is the explicit route of the request: the
		// deployment routes in the manual mode, so the client names the route
		// and the controller checks it against the catalogue.
		Override: &routing.ManualOverride{ModelAlias: alias},
	})
	if err != nil {
		return decision{}, fmt.Errorf("agent: encode routing request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		i.url(i.ControllerURL, "/v1/routing/select"), bytes.NewReader(body))
	if err != nil {
		return decision{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	i.authorize(req, i.Token)

	resp, err := i.httpClient().Do(req)
	if err != nil {
		return decision{}, fmt.Errorf("%w: %w", ErrControllerUnavailable, err)
	}
	defer resp.Body.Close()
	payload, err := readBody(resp.Body)
	if err != nil {
		return decision{}, fmt.Errorf("agent: read routing answer: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusConflict:
		// The controller answers a request without a route with the decision
		// body, so the reason is in there.
		return decision{}, fmt.Errorf("%w: %s", ErrNoDecision, detail(payload))
	case resp.StatusCode >= 500:
		return decision{}, fmt.Errorf("%w: status %d: %s", ErrControllerUnavailable, resp.StatusCode, detail(payload))
	default:
		return decision{}, fmt.Errorf("agent: routing request rejected with status %d: %s", resp.StatusCode, detail(payload))
	}
	var out struct {
		Decision decision `json:"decision"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return decision{}, fmt.Errorf("agent: decode routing decision: %w", err)
	}
	if out.Decision.DecisionID == "" {
		return decision{}, errors.New("agent: routing answer carried no decision id")
	}
	if out.Decision.SelectedAlias == "" {
		return decision{}, fmt.Errorf("%w: the controller answered without an alias", ErrNoDecision)
	}
	// The decision has to be the decision of this request: a decision for
	// another alias would bind the dispatch to a route nobody asked for.
	if out.Decision.SelectedAlias != alias {
		return decision{}, fmt.Errorf("agent: the controller selected %q, the request asked for %q", out.Decision.SelectedAlias, alias)
	}
	return out.Decision, nil
}

// decisionDocumentVersion is the schema version of the decision document the
// injector understands. A document of another version is refused: the
// meaning of its fields may have changed, and a half-understood decision is
// worse than a refused one.
const decisionDocumentVersion = 1

// decisionDoc is the document the controller serves for one decision.
type decisionDoc struct {
	DocumentVersion  int    `json:"document_version"`
	ChosenDeployment string `json:"chosen_deployment"`
	DecisionID       string `json:"decision_id"`
	SessionID        string `json:"session_id"`
}

// Readback reads the decision of the controller and returns the deployment
// it names. The readback is what makes the request dispatchable: the
// deployment identity is the model the gateway resolves, and the injector
// has no registry of its own that could answer it.
func (i *Injector) Readback(ctx context.Context, decisionID, sessionID string) (string, error) {
	// The readback is a control request as well, and it is bounded the same
	// way: a decision that cannot be read back in time is a refusal, not a
	// dispatch without a decision.
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	u := i.url(i.ControllerURL, "/v1/alias/decisions/"+decisionID) + "?session_id=" + sessionID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	i.authorize(req, i.Token)
	resp, err := i.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrControllerUnavailable, err)
	}
	defer resp.Body.Close()
	payload, err := readBody(resp.Body)
	if err != nil {
		return "", fmt.Errorf("agent: read decision document: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("agent: the decision could not be read back with status %d: %s", resp.StatusCode, detail(payload))
	}
	var doc decisionDoc
	if err := json.Unmarshal(payload, &doc); err != nil {
		return "", fmt.Errorf("agent: decode decision document: %w", err)
	}
	// The document carries the version of its schema, and the injector
	// understands one version only. A document of another version describes
	// fields whose meaning may have changed, so it is refused here, before
	// the gateway request is built: a decision that is not understood is not
	// a decision that may be dispatched on.
	if doc.DocumentVersion != decisionDocumentVersion {
		return "", fmt.Errorf("agent: the decision document has the version %d, the injector understands the version %d only",
			doc.DocumentVersion, decisionDocumentVersion)
	}
	if doc.DecisionID != decisionID || doc.SessionID != sessionID {
		return "", errors.New("agent: the decision document is the identity of another decision")
	}
	if doc.ChosenDeployment == "" || doc.ChosenDeployment == "__no_route__" {
		return "", fmt.Errorf("%w: the decision names no deployment", ErrNoDecision)
	}
	return doc.ChosenDeployment, nil
}

// Inject asks for one decision of the request, reads it back and builds the
// request for the gateway. The returned request carries the identity of the
// decision and the virtual key of the deployment; the decision itself is
// consumed by the gateway, right before the dispatch.
//
// Every failure here is a refusal: the caller must not dispatch a request
// that carries no decision of the controller.
func (i *Injector) Inject(ctx context.Context, body []byte, sessionID string) (*http.Request, error) {
	if strings.TrimSpace(i.GatewayURL) == "" {
		return nil, errors.New("agent: GatewayURL is not configured")
	}
	alias, capabilities, body, err := request(body)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = i.SessionID
	}
	dec, err := i.Select(ctx, alias, sessionID, capabilities)
	if err != nil {
		return nil, err
	}
	deployment, err := i.Readback(ctx, dec.DecisionID, sessionID)
	if err != nil {
		return nil, err
	}
	// The model of the request is the deployment the decision names: the
	// gateway resolves the provider and the model of the request from it.
	body, err = withModel(body, deployment)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		i.url(i.GatewayURL, "/v1/chat/completions"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(DecisionHeader, dec.DecisionID)
	req.Header.Set(SessionHeader, sessionID)
	if i.VirtualKey != "" {
		req.Header.Set(VirtualKeyHeader, string(i.VirtualKey))
	}
	return req, nil
}

// request reads the model of a chat body and the capabilities it describes.
// The body is returned unchanged: the model is rewritten by withModel once
// the decision names the deployment.
func request(body []byte) (string, routing.RequiredCapabilities, []byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", routing.RequiredCapabilities{}, nil, fmt.Errorf("agent: the chat body must be a JSON object: %w", err)
	}
	// "null" unmarshals into a nil map without an error, so the check cannot
	// be the unmarshal alone: indexing it below would panic.
	if fields == nil {
		return "", routing.RequiredCapabilities{}, nil, errors.New("agent: the chat body must be a JSON object, got null")
	}
	raw, ok := fields["model"]
	if !ok {
		return "", routing.RequiredCapabilities{}, nil, errors.New("agent: the request names no model")
	}
	var alias string
	if err := json.Unmarshal(raw, &alias); err != nil {
		return "", routing.RequiredCapabilities{}, nil, fmt.Errorf("agent: the model of the request must be a string: %w", err)
	}
	if strings.TrimSpace(alias) == "" {
		return "", routing.RequiredCapabilities{}, nil, errors.New("agent: the request names no model")
	}
	capabilities := routing.RequiredCapabilities{}
	if stream, ok := fields["stream"]; ok {
		// The client describes the streaming as a boolean, or it does not
		// describe it at all. A value of another shape is not a request the
		// injector may guess about: the capabilities are the hard
		// requirements of the selection, and a wrong one selects a deployment
		// that cannot answer the request. Such a request is refused here,
		// before the controller is asked.
		if isNull(stream) {
			return "", routing.RequiredCapabilities{}, nil, errors.New("agent: the stream of the request must be a boolean, got null")
		}
		var on bool
		if err := json.Unmarshal(stream, &on); err != nil {
			return "", routing.RequiredCapabilities{}, nil, fmt.Errorf("agent: the stream of the request must be a boolean: %w", err)
		}
		capabilities.Streaming = on
	}
	if tools, ok := fields["tools"]; ok && !isNull(tools) {
		capabilities.ToolCalling = true
	}
	if format, ok := fields["response_format"]; ok && !isNull(format) {
		capabilities.StructuredOutput = true
	}
	return alias, capabilities, body, nil
}

// isNull reports whether a raw value is the JSON null.
func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// withModel returns the body of the request with the model replaced by the
// deployment the decision named.
func withModel(body []byte, deployment string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("agent: the chat body must be a JSON object: %w", err)
	}
	model, err := json.Marshal(deployment)
	if err != nil {
		return nil, fmt.Errorf("agent: encode deployment: %w", err)
	}
	fields["model"] = model
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("agent: encode chat body: %w", err)
	}
	return out, nil
}

// ServeHTTP is the local endpoint of the injector: it answers the requests of
// a generic client and forwards them to the gateway with the decision of the
// controller. A request that cannot carry a decision is refused here, before
// the gateway and therefore before any provider.
func (i *Injector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "the injector answers POST requests only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "the body of the request could not be read", http.StatusBadRequest)
		return
	}
	sessionID := strings.TrimSpace(r.Header.Get(SessionHeaderClient))
	if sessionID == "" {
		sessionID = i.SessionID
	}
	req, err := i.Inject(r.Context(), body, sessionID)
	if err != nil {
		// The request is refused, not dispatched: the client sees the reason
		// and no provider is called.
		status := http.StatusBadGateway
		if errors.Is(err, ErrNoDecision) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	resp, err := i.gatewayClient().Do(req)
	if err != nil {
		http.Error(w, "the gateway could not be reached", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for name, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	// The answer of the gateway is streamed to the client as it arrives: a
	// stream that was read whole before it was written would hold the whole
	// answer of a request in memory.
	flush, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flush != nil {
				flush.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// defaultTransport carries the transport limits of both hops: the connection,
// the handshake and the wait for the headers of the answer. They bound the
// way to the answer, not the answer itself.
var defaultTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	// A transport with its own dialer speaks HTTP/2 only when it is told to:
	// the gateway of a deployment can be reached over HTTP/2, and the
	// protocol is not lost on the way there.
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	IdleConnTimeout:       90 * time.Second,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   32,
}

// defaultHTTP is shared so an injector with no HTTP set still reuses
// connections.
//
// It carries no absolute timeout, and that is deliberate: the timeout of a
// client bounds the reading of the body of the answer as well, so it would
// cut a streamed answer of the gateway in the middle. The control hop is
// bounded by the deadline of its request (controlTimeout), and the inference
// hop is bounded by the cancellation of the caller.
var defaultHTTP = &http.Client{Transport: defaultTransport}

func (i *Injector) httpClient() *http.Client {
	if i.HTTP != nil {
		return i.HTTP
	}
	return defaultHTTP
}

// gatewayClient returns the client of the inference hop.
//
// The absolute timeout of the client is not applied there: it bounds the
// reading of the body of the answer, and a streamed answer of the gateway
// lives as long as the provider keeps writing. The transport limits and the
// connection pool of the client stay.
func (i *Injector) gatewayClient() *http.Client {
	if i.HTTP == nil {
		return defaultHTTP
	}
	if i.HTTP.Timeout <= 0 {
		return i.HTTP
	}
	streaming := *i.HTTP
	streaming.Timeout = 0
	return &streaming
}

func (i *Injector) authorize(req *http.Request, secret settings.Secret) {
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+string(secret))
	}
}

func (i *Injector) url(base, path string) string {
	return strings.TrimRight(base, "/") + path
}

// readBody reads one answer of the controller. A body that exceeds the cap
// is an error, not a silently truncated body.
func readBody(r io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxBody {
		return nil, fmt.Errorf("agent: the answer exceeds the body cap: %d bytes", len(payload))
	}
	return payload, nil
}

// detail renders the error envelope of the controller for a message. A body
// that is not that envelope is described, never echoed: an unrecognised
// response has no guarantee of being credential-free.
func detail(payload []byte) string {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &env); err != nil || env.Error.Code == "" {
		return "unrecognised error response"
	}
	if env.Error.Message == "" {
		return env.Error.Code
	}
	return env.Error.Code + ": " + env.Error.Message
}
