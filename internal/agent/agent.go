// Package agent is the agent-side half of the routing contract: ask the
// controller for a route, call the LiteLLM proxy directly with the alias it
// returned, and report the attempt back.
//
// The controller is a decision point, never a data path: the prompt and the
// stream go to the proxy, and only task metadata and a session id ever reach
// the controller. See docs/agent-integration.md (issue #20).
package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// Outcomes the usage endpoint accepts, for the caller that finishes a stream
// itself. Chat distinguishes the three a response can prove: it completed, it
// carried no usable output, or it stopped before its end.
const (
	OutcomeSuccess                = "SUCCESS"
	OutcomeFailedBeforeFirstToken = "FAILED_BEFORE_FIRST_TOKEN"
	OutcomePartialStream          = "PARTIAL_STREAM"
	OutcomeCancelled              = "CANCELLED"
	OutcomeAmbiguous              = "AMBIGUOUS"
)

// Provenance values the usage endpoint accepts for a token count: which
// channel produced the number. Nothing here estimates on its own, so the
// default for a count this client received from the proxy is proxy_reported.
const (
	ProvenanceProviderReported = "provider_reported"
	ProvenanceProxyReported    = "proxy_reported"
	ProvenanceAgentReported    = "agent_reported"
	ProvenanceEstimated        = "estimated"
)

// Route sources the usage endpoint accepts: where the route the attempt used
// came from.
const (
	RouteSourceController = "controller"
	RouteSourceManual     = "manual"
)

// Stream states the usage endpoint accepts: how far the response stream got.
const (
	StreamNotStreamed = "not_streamed"
	StreamComplete    = "complete"
	StreamInterrupted = "interrupted"
)

// Error classes the usage endpoint accepts: the normalized reason an attempt
// failed. They are classes, never provider messages.
const (
	ErrorTimeout        = "timeout"
	ErrorRateLimited    = "rate_limited"
	ErrorAuth           = "auth"
	ErrorInvalidRequest = "invalid_request"
	ErrorProvider       = "provider_error"
	ErrorNetwork        = "network"
	ErrorUnknown        = "unknown"
)

// Source is the usage-report channel this client reports under.
const Source = "agent.usage_report"

// ErrControllerUnavailable means the controller could not answer at all: no
// connection, or a 5xx. Nothing was routed.
var ErrControllerUnavailable = errors.New("agent: controller unavailable")

// ErrNoRoute means the controller answered and had no eligible model. It is a
// policy answer, so it is never replaced by the configured manual route.
var ErrNoRoute = errors.New("agent: no eligible route")

// maxBody bounds one response body on either hop. A chat body that exceeds it is
// an error, not a silently truncated body.
const maxBody = 8 << 20

// defaultTimeout bounds one hop when HTTP is nil. A streaming agent owns its own
// transport: a stream can outlive any fixed cap.
const defaultTimeout = 60 * time.Second

const requestIDHeader = "X-Request-Id"

// selfReportedHeader tells the proxy that this client reports the attempt
// itself, so the proxy-origin channel of the usage shim keeps silent for it.
// The header carries a credential, not a flag: the proxy trusts it only when
// it names the secret the deployment configured, so a client that does not
// know it cannot silence the proxy's own accounting.
const selfReportedHeader = "X-Quota-Router-Self-Reported"

// Client is one agent's routing client. Both hops go over HTTP itself; there is
// no shared state between an agent process and this struct.
type Client struct {
	// ControllerURL is the controller root, for example http://127.0.0.1:8080.
	ControllerURL string
	// ProxyURL is the LiteLLM root, for example http://127.0.0.1:4000.
	ProxyURL string
	// Token is the controller bearer token
	// (QUOTA_ROUTER_AUTH__TOKEN). Empty refuses nothing here: the controller
	// answers 401, which this client surfaces rather than falling back.
	Token settings.Secret
	// ProxyKey is the proxy's master key, sent as the bearer token on the model
	// call. Empty sends no Authorization header.
	ProxyKey settings.Secret
	// SelfReportedSecret is the credential the proxy checks before it stays
	// silent for this client's own attempt. It is the same value the proxy
	// deployment holds in QUOTA_ROUTER_SELF_REPORTED_SECRET. Empty sends no
	// self-reported header at all: the proxy then accounts the attempt like
	// any other one, and the attempt is on record twice.
	SelfReportedSecret settings.Secret
	// Manual is the explicit route an operator pins for controller outages. The
	// zero value fails closed.
	Manual ManualRoute
	// HTTP is the transport both hops use. Nil means a bounded default.
	HTTP *http.Client
}

// ManualRoute is an operator's explicit stand-in for the controller. It is used
// only when the controller cannot answer, never to override an answer it gave,
// and the usage rows it produces carry no decision id because no decision
// existed.
type ManualRoute struct {
	Alias string
	// Provider is required with Alias: a usage report names the provider, and
	// the agent cannot derive it from an alias.
	Provider string
}

// Routed is the route one agent request uses, plus the ids that correlate the
// decision, the model call and the usage report.
type Routed struct {
	// Alias is the catalogue alias to call the proxy with.
	Alias string
	// Provider is the provider that alias belongs to.
	Provider string
	// SessionID is the agent session the decision belongs to. It travels with
	// the proxy request so the alias plugin can fetch that session's decision.
	SessionID string
	// DecisionID is the controller's routing decision. Empty for a manual route.
	DecisionID string
	// RequestID is minted here, sent to the controller and the proxy as
	// X-Request-Id, and reused as the usage report's request_id.
	RequestID string
	// TaskClass is the class of work the routing request described, when it
	// named one. It travels with the usage report so the stored event says
	// what kind of work it was.
	TaskClass string
	// Manual reports that the controller could not answer and Manual was used.
	Manual bool
}

// Usage is what the proxy reported for one attempt. A nil count was not
// reported; it is not zero.
type Usage struct {
	InputTokens  *int
	OutputTokens *int
}

// Reply is one non-streaming proxy response, unchanged.
type Reply struct {
	Status int
	Body   []byte
	// Usage is nil when the proxy reported no usage object.
	Usage *Usage
	// Outcome is SUCCESS for a 2xx response and FAILED_BEFORE_FIRST_TOKEN
	// otherwise: a complete response cannot end in a partial stream.
	Outcome string
	// ErrorClass is the normalized reason the response failed, empty for a 2xx
	// response. It is a bounded class, never a provider message.
	ErrorClass string
	// Latency is how long the call took, measured by this client.
	Latency time.Duration
}

// Attempt is one finished attempt as the usage endpoint records it.
type Attempt struct {
	// Number is the 1-based attempt within the request; 0 means the first.
	Number int
	// Outcome is one of the Outcome constants. Empty is stored as UNKNOWN.
	Outcome string
	// ErrorClass is the normalized reason the attempt failed, when it failed.
	// It is a bounded class, never a provider message.
	ErrorClass string
	// StreamState says whether the response was streamed and how far it got.
	// Empty means the reporter did not say.
	StreamState string
	// Counts the provider reported. Nil stays missing, never zero.
	InputTokens  *int
	OutputTokens *int
	// Provenance says which channel produced the counts. It defaults to
	// agent_reported, because this client is the one reporting them; set
	// ProvenanceEstimated only for a count this installation derived, for
	// example by counting tokens on a stream that returned no usage object.
	Provenance string
	// InputProvenance and OutputProvenance say which channel produced one
	// count each. Empty means the common Provenance applies to that count, so
	// a reporter that cannot tell the two apart names one channel and stays
	// simple, while one that can (a provider count beside a locally counted
	// one) names both.
	InputProvenance  string
	OutputProvenance string
	// TTFTMS and LatencyMS are the measured time to the first token and the
	// total time. Nil means the measurement was not taken; it is not zero.
	TTFTMS, LatencyMS *int64
}

// Attempt turns a complete reply into the attempt a report carries.
func (r Reply) Attempt(number int) Attempt {
	// A Reply is a non-streaming response by definition, so the state is known:
	// nothing was streamed, whatever the outcome says.
	a := Attempt{Number: number, Outcome: r.Outcome, ErrorClass: r.ErrorClass, StreamState: StreamNotStreamed}
	if r.Usage != nil {
		a.InputTokens = r.Usage.InputTokens
		a.OutputTokens = r.Usage.OutputTokens
		// The counts came from the proxy's response, so the proxy reported them.
		a.Provenance = ProvenanceProxyReported
	}
	if r.Latency > 0 {
		ms := r.Latency.Milliseconds()
		a.LatencyMS = &ms
	}
	return a
}

// Route asks the controller for a route. req is the versioned contract, sent
// unchanged: the client adds an id, never task metadata the caller did not set.
//
// When the controller cannot answer and Manual is configured, the manual route
// is returned with Manual set and a nil error. Every other failure is surfaced.
func (c *Client) Route(ctx context.Context, req routing.RouteRequest) (Routed, error) {
	if strings.TrimSpace(c.ControllerURL) == "" {
		return Routed{}, errors.New("agent: ControllerURL is not configured")
	}
	if c.Manual.Alias != "" && c.Manual.Provider == "" {
		return Routed{}, errors.New("agent: Manual.Alias needs Manual.Provider; a usage report names the provider")
	}
	if err := req.Validate(); err != nil {
		return Routed{}, fmt.Errorf("agent: %w", err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Routed{}, fmt.Errorf("agent: encode route request: %w", err)
	}
	id := newRequestID()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(c.ControllerURL, "/v1/route"), bytes.NewReader(body))
	if err != nil {
		return Routed{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(requestIDHeader, id)
	c.authorize(httpReq, c.Token)

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return c.unavailable(id, string(req.TaskClass), err)
	}
	defer resp.Body.Close()
	payload, err := readBody(resp.Body)
	if err != nil {
		return Routed{}, fmt.Errorf("agent: read route response: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusOK:
		var out struct {
			Decision routing.Decision `json:"decision"`
		}
		if err := json.Unmarshal(payload, &out); err != nil {
			return Routed{}, fmt.Errorf("agent: decode route decision: %w", err)
		}
		d := out.Decision
		if d.DecisionID == "" {
			return Routed{}, errors.New("agent: route response carried no decision")
		}
		if d.SelectedAlias == "" {
			return Routed{}, fmt.Errorf("%w: %s", ErrNoRoute, strings.Join(d.Reasons, "; "))
		}
		// A route without a provider is unusable: the usage report requires one
		// and the agent cannot derive it from an alias. Fail here, where the
		// cause is visible, rather than at report time.
		if d.SelectedProvider == "" {
			return Routed{}, fmt.Errorf("agent: route response selected %q without a provider", d.SelectedAlias)
		}
		return Routed{
			Alias:      d.SelectedAlias,
			Provider:   d.SelectedProvider,
			SessionID:  req.SessionID,
			DecisionID: d.DecisionID,
			RequestID:  id,
			TaskClass:  string(req.TaskClass),
		}, nil
	case resp.StatusCode == http.StatusConflict:
		// The controller answers a no-route with the decision body, so the
		// reason is in there: the refusal says which condition left the
		// request without a route.
		return Routed{}, fmt.Errorf("%w: %s", ErrNoRoute, noRouteDetail(payload))
	case resp.StatusCode >= 500:
		return c.unavailable(id, string(req.TaskClass), fmt.Errorf("status %d: %s", resp.StatusCode, errorDetail(payload)))
	default:
		return Routed{}, fmt.Errorf("agent: routing request rejected with status %d: %s", resp.StatusCode, errorDetail(payload))
	}
}

// ProxyRequest builds the model call for a routed decision: the caller's body
// with "model" replaced by the routed alias, addressed to the proxy. The caller
// owns the transport, so a streaming agent reads the SSE body as it arrives and
// the controller is never in the data path.
func (c *Client) ProxyRequest(ctx context.Context, routed Routed, body []byte) (*http.Request, error) {
	if strings.TrimSpace(c.ProxyURL) == "" {
		return nil, errors.New("agent: ProxyURL is not configured")
	}
	if routed.Alias == "" {
		return nil, errors.New("agent: routed alias is empty")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("agent: chat body must be a JSON object: %w", err)
	}
	// "null" unmarshals into a nil map with no error, so the check cannot be the
	// unmarshal alone: indexing it below would panic.
	if fields == nil {
		return nil, errors.New("agent: chat body must be a JSON object, got null")
	}
	// Rewriting model is the point: the proxy is called with the alias the
	// controller returned, not with one the caller guessed.
	alias, err := json.Marshal(routed.Alias)
	if err != nil {
		return nil, fmt.Errorf("agent: encode alias: %w", err)
	}
	fields["model"] = alias
	if err := setHandoffMetadata(fields, routed.DecisionID, routed.SessionID); err != nil {
		return nil, err
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("agent: encode chat body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(c.ProxyURL, "/v1/chat/completions"), bytes.NewReader(out))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if routed.RequestID != "" {
		req.Header.Set(requestIDHeader, routed.RequestID)
	}
	// The proxy must not add a row of its own for this attempt: the agent
	// reports it, so a proxy-origin row would be a second row for the same
	// attempt (docs/request-usage.md). The header carries the deployment's
	// credential, not a flag: the proxy trusts it only when it names the
	// secret it holds, so any other client that sets the header is still
	// accounted.
	if c.SelfReportedSecret != "" {
		req.Header.Set(selfReportedHeader, string(c.SelfReportedSecret))
	}
	c.authorize(req, c.ProxyKey)
	return req, nil
}

// setHandoffMetadata owns the two reserved metadata keys. A controller route
// overwrites them with verified ids; a manual route removes them, so a caller
// cannot smuggle an earlier decision into a route the controller did not make.
// Unrelated metadata is preserved.
func setHandoffMetadata(fields map[string]json.RawMessage, decisionID, sessionID string) error {
	if (decisionID == "") != (sessionID == "") {
		return errors.New("agent: routed decision id and session id must be set together")
	}
	raw, present := fields["metadata"]
	if !present && decisionID == "" {
		return nil
	}
	metadata := map[string]json.RawMessage{}
	if present {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return fmt.Errorf("agent: chat metadata must be a JSON object: %w", err)
		}
		if metadata == nil {
			metadata = map[string]json.RawMessage{}
		}
	}
	if decisionID == "" {
		delete(metadata, "decision_id")
		delete(metadata, "session_id")
		if len(metadata) == 0 {
			delete(fields, "metadata")
			return nil
		}
		out, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		fields["metadata"] = out
		return nil
	}
	var err error
	if metadata["decision_id"], err = json.Marshal(decisionID); err != nil {
		return err
	}
	if metadata["session_id"], err = json.Marshal(sessionID); err != nil {
		return err
	}
	out, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	fields["metadata"] = out
	return nil
}

// Chat performs one non-streaming model call through the proxy. A streaming
// caller uses ProxyRequest instead and reports its own Attempt.
//
// A failed call is an error and nothing else. Use ChatAttempt when the failed
// call must also be reported.
func (c *Client) Chat(ctx context.Context, routed Routed, body []byte) (Reply, error) {
	reply, _, err := c.ChatAttempt(ctx, routed, body)
	return reply, err
}

// ChatAttempt performs the call and returns the attempt that must be
// reported, including when the call failed.
//
// A failed call is an attempt like any other. Without it the usage history
// would show a request that apparently never happened, while the provider may
// well have served it. The attempt says how far the call got: a failure before
// the request left this process is not ambiguous, and a failure after it is,
// because nothing in the failure says whether the provider answered. A
// response that stopped before its end is not ambiguous either: the provider
// answered, so only the completeness of the answer is missing.
//
// The returned attempt carries no number: only the caller knows which attempt
// of the request this is.
func (c *Client) ChatAttempt(ctx context.Context, routed Routed, body []byte) (Reply, Attempt, error) {
	req, err := c.ProxyRequest(ctx, routed, body)
	if err != nil {
		// The request was never built, so nothing was dispatched and nothing
		// about the attempt is ambiguous.
		return Reply{}, Attempt{Outcome: OutcomeFailedBeforeFirstToken, ErrorClass: ErrorInvalidRequest}, err
	}
	// The trace tells a failure that happened on the wire apart from one that
	// happened before the request was written. Headers count: a request whose
	// headers were written reached the provider, so a failure after that is
	// ambiguous even when the body never arrived.
	var dispatched atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteHeaders: func() { dispatched.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { dispatched.Store(true) },
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))

	started := time.Now()
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Reply{}, failedAttempt(dispatched.Load(), time.Since(started), err), fmt.Errorf("agent: call proxy: %w", err)
	}
	defer resp.Body.Close()
	payload, err := readBody(resp.Body)
	if err != nil {
		// The provider answered and the body stopped before its end: the
		// request was served, and only the completeness of the answer is
		// missing. That is not an ambiguous attempt - the provider did answer,
		// so nobody has to guess whether it was served - it is a response that
		// did not arrive whole. What stopped it is another matter, and
		// incompleteAttempt tells a cancelled call, an expired deadline and a
		// refused oversized response apart.
		return Reply{}, incompleteAttempt(ctx, time.Since(started), err), fmt.Errorf("agent: read proxy response: %w", err)
	}
	outcome := OutcomeFailedBeforeFirstToken
	errorClass := ""
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		outcome = OutcomeSuccess
	} else {
		// The provider answered and refused: the status says why, and the
		// attempt says so in the same bounded vocabulary a transport failure
		// uses. The outcome stays what it is: a complete response cannot end
		// in a partial stream.
		errorClass = statusErrorClass(resp.StatusCode)
	}
	reply := Reply{
		Status:     resp.StatusCode,
		Body:       payload,
		Usage:      parseUsage(payload),
		Outcome:    outcome,
		ErrorClass: errorClass,
		Latency:    time.Since(started),
	}
	return reply, reply.Attempt(0), nil
}

// statusErrorClass names an unsuccessful HTTP response in the bounded
// vocabulary the store accepts.
//
// Only the status code is read. The provider's own message is never inspected
// and never persisted: a class is what an operator aggregates on, and a message
// is where a credential or a prompt would end up.
func statusErrorClass(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return ErrorRateLimited
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return ErrorAuth
	case status == http.StatusRequestTimeout:
		return ErrorTimeout
	case status >= 500:
		return ErrorProvider
	case status >= 400:
		return ErrorInvalidRequest
	default:
		return ErrorUnknown
	}
}

// failedAttempt classifies a failed call. A failure after the request reached
// the network is ambiguous: the provider may have served it, and the failure
// itself does not say otherwise. A failure before that is a failure, not a
// maybe.
func failedAttempt(dispatched bool, elapsed time.Duration, err error) Attempt {
	a := Attempt{}
	if elapsed > 0 {
		ms := elapsed.Milliseconds()
		a.LatencyMS = &ms
	}
	if errors.Is(err, context.Canceled) {
		// The caller abandoned the attempt; that is not the provider failing,
		// and it is not a maybe either.
		a.Outcome = OutcomeCancelled
		return a
	}
	if dispatched {
		a.Outcome = OutcomeAmbiguous
	} else {
		a.Outcome = OutcomeFailedBeforeFirstToken
	}
	a.ErrorClass = transportErrorClass(err)
	return a
}

// incompleteAttempt classifies a response that stopped before its end.
//
// The provider answered, so the attempt is not ambiguous: nothing is unknown
// about whether the request was served. What stopped the body differs, and so
// does the classification:
//
//   - the caller cancelled the call: the caller stopped it, so the attempt is
//     CANCELLED and no failure class applies;
//   - the caller's deadline expired: the answer was cut short by the deadline;
//   - the response exceeded the local body limit: this client stopped
//     reading, so the attempt produced no output; whether the upstream
//     response ended is unknown;
//   - the connection broke: the provider's answer was cut short.
func incompleteAttempt(ctx context.Context, elapsed time.Duration, err error) Attempt {
	a := Attempt{Outcome: OutcomePartialStream, StreamState: StreamInterrupted}
	if elapsed > 0 {
		ms := elapsed.Milliseconds()
		a.LatencyMS = &ms
	}
	// The transport reports a cancelled body read as "request canceled", so the
	// error alone does not say who stopped it. The context does.
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		// The caller walked away while the body was still arriving: the
		// response was cut short by the cancellation, not by the provider.
		a.Outcome = OutcomeCancelled
		return a
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The deadline of the caller expired mid-body. The answer is
		// incomplete, and the reason is the deadline.
		a.ErrorClass = ErrorTimeout
		return a
	}
	if errors.Is(err, errBodyTooLarge) {
		// The response exceeded the local body limit and this client stopped
		// reading, so the attempt produced no output. Whether the upstream
		// response ended is unknown: the body was never read to its end.
		// shortcut: the class is unknown, because the bounded vocabulary has
		// no class for a refusal of our own and adding one is a wire change
		// this client cannot make on its own.
		a.Outcome = OutcomeFailedBeforeFirstToken
		a.StreamState = StreamNotStreamed
		a.ErrorClass = ErrorUnknown
		return a
	}
	a.ErrorClass = transportErrorClass(err)
	return a
}

// transportErrorClass names a transport failure in the bounded vocabulary the
// store accepts. It is a class, never a provider message.
func transportErrorClass(err error) string {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrorTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTimeout
	}
	return ErrorNetwork
}

// ReportAttempt reports one attempt and returns the call error unchanged.
//
// A failed report is joined with the call error, never replaces it: the caller
// must still learn why the call failed, and the lost telemetry stays visible
// beside it.
func (c *Client) ReportAttempt(ctx context.Context, routed Routed, attempt Attempt, callErr error) error {
	if err := c.Report(ctx, routed, attempt); err != nil {
		return errors.Join(callErr, fmt.Errorf("agent: report usage: %w", err))
	}
	return callErr
}

// Report sends one finished attempt to the controller, correlated by the ids
// Route minted and the decision it received. It is safe to repeat: the endpoint
// deduplicates on (request_id, attempt).
func (c *Client) Report(ctx context.Context, routed Routed, attempt Attempt) error {
	if strings.TrimSpace(c.ControllerURL) == "" {
		return errors.New("agent: ControllerURL is not configured")
	}
	if routed.RequestID == "" {
		return errors.New("agent: routed request id is empty")
	}
	if routed.Provider == "" {
		return errors.New("agent: routed provider is empty; a usage record requires it")
	}
	if attempt.Provenance == "" {
		// This client is the one reporting the counts, and it does not know
		// which upstream channel produced them. It says so rather than
		// claiming the provider reported them.
		attempt.Provenance = ProvenanceAgentReported
	}
	// A count's own provenance wins; the common one is the fallback for a
	// reporter that names one channel for the whole attempt.
	inputProvenance := attempt.InputProvenance
	if inputProvenance == "" {
		inputProvenance = attempt.Provenance
	}
	outputProvenance := attempt.OutputProvenance
	if outputProvenance == "" {
		outputProvenance = attempt.Provenance
	}
	body, err := json.Marshal(usageBody{
		RequestID:        routed.RequestID,
		Attempt:          attempt.Number,
		Provider:         routed.Provider,
		Model:            routed.Alias,
		TaskClass:        routed.TaskClass,
		RouteSource:      routeSource(routed),
		InputTokens:      attempt.InputTokens,
		OutputTokens:     attempt.OutputTokens,
		InputProvenance:  inputProvenance,
		OutputProvenance: outputProvenance,
		Source:           Source,
		Outcome:          attempt.Outcome,
		ErrorClass:       attempt.ErrorClass,
		StreamState:      attempt.StreamState,
		TTFTMS:           attempt.TTFTMS,
		LatencyMS:        attempt.LatencyMS,
		DecisionID:       routed.DecisionID,
	})
	if err != nil {
		return fmt.Errorf("agent: encode usage report: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(c.ControllerURL, "/v1/usage"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(requestIDHeader, routed.RequestID)
	c.authorize(httpReq, c.Token)

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return fmt.Errorf("agent: report usage: %w", err)
	}
	defer resp.Body.Close()
	payload, err := readBody(resp.Body)
	if err != nil {
		return fmt.Errorf("agent: read usage response: %w", err)
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("agent: usage report rejected with status %d: %s", resp.StatusCode, errorDetail(payload))
	}
	return nil
}

// routeSource says where the route the attempt used came from: the
// controller's decision, or the manual fallback used when the controller could
// not answer.
func routeSource(routed Routed) string {
	if routed.Manual {
		return RouteSourceManual
	}
	return RouteSourceController
}

// usageBody is this client's view of the POST /v1/usage contract
// (docs/request-usage.md). The endpoint rejects unknown fields, so it carries no
// content beyond these.
type usageBody struct {
	RequestID        string `json:"request_id"`
	Attempt          int    `json:"attempt,omitempty"`
	Provider         string `json:"provider"`
	Model            string `json:"model,omitempty"`
	TaskClass        string `json:"task_class,omitempty"`
	RouteSource      string `json:"route_source,omitempty"`
	InputTokens      *int   `json:"input_tokens,omitempty"`
	OutputTokens     *int   `json:"output_tokens,omitempty"`
	InputProvenance  string `json:"input_provenance,omitempty"`
	OutputProvenance string `json:"output_provenance,omitempty"`
	Source           string `json:"source"`
	Outcome          string `json:"outcome,omitempty"`
	ErrorClass       string `json:"error_class,omitempty"`
	StreamState      string `json:"stream_state,omitempty"`
	TTFTMS           *int64 `json:"ttft_ms,omitempty"`
	LatencyMS        *int64 `json:"latency_ms,omitempty"`
	DecisionID       string `json:"decision_id,omitempty"`
}

func (c *Client) unavailable(id, taskClass string, cause error) (Routed, error) {
	// A cancelled or expired caller is not an outage. Substituting a manual route
	// here would let an abandoned request continue down another path, so the
	// caller's own error is returned unchanged and errors.Is still matches it.
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return Routed{}, fmt.Errorf("agent: %w", cause)
	}
	if c.Manual.Alias == "" {
		return Routed{}, fmt.Errorf("%w: %w", ErrControllerUnavailable, cause)
	}
	return Routed{Alias: c.Manual.Alias, Provider: c.Manual.Provider, RequestID: id, TaskClass: taskClass, Manual: true}, nil
}

// defaultHTTP is shared so a client with no HTTP set still reuses connections.
var defaultHTTP = &http.Client{Timeout: defaultTimeout}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) authorize(req *http.Request, secret settings.Secret) {
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+string(secret))
	}
}

func (c *Client) url(base, path string) string {
	return strings.TrimRight(base, "/") + path
}

// ParseUsage reads the token counts from a proxy response body, for a streaming
// caller that reassembles the final chunk itself. Nil means the response carried
// no usage object; a count inside it may still be nil, and a reported zero is a
// value.
func ParseUsage(payload []byte) *Usage { return parseUsage(payload) }

func parseUsage(payload []byte) *Usage {
	var out struct {
		Usage *struct {
			PromptTokens     *int `json:"prompt_tokens"`
			CompletionTokens *int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(payload, &out); err != nil || out.Usage == nil {
		return nil
	}
	return &Usage{InputTokens: out.Usage.PromptTokens, OutputTokens: out.Usage.CompletionTokens}
}

// errorDetail renders the controller's error envelope for a message. A body
// that is not that envelope is described, never echoed: an unrecognised
// response has no guarantee of being credential-free.
func errorDetail(payload []byte) string {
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

// noRouteDetail renders the reason of a no-route answer.
//
// The controller answers a no-route with the decision body, which names the
// condition that left the request without a route. A body that is not a
// decision falls back to the error envelope, and a body that is neither is
// described, never echoed.
func noRouteDetail(payload []byte) string {
	var out struct {
		Decision routing.Decision `json:"decision"`
	}
	if err := json.Unmarshal(payload, &out); err == nil {
		d := out.Decision
		if d.NoRouteReason != "" {
			return d.NoRouteReason
		}
		if len(d.Reasons) > 0 {
			return strings.Join(d.Reasons, "; ")
		}
	}
	return errorDetail(payload)
}

// errBodyTooLarge means a response exceeded the body cap. It is its own error
// so the caller can tell an unusable response from a broken connection.
var errBodyTooLarge = errors.New("response exceeds the body cap")

func readBody(r io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxBody {
		return nil, fmt.Errorf("%w: %d bytes", errBodyTooLarge, len(payload))
	}
	return payload, nil
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
