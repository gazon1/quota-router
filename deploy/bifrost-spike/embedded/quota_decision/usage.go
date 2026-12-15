package quota_decision

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// The outcomes of an attempt, as the Controller knows them.
const (
	requestIDHeader = "x-quota-request-id"
	attemptHeader   = "x-quota-attempt"

	outcomeSuccess                = "SUCCESS"
	outcomePartialStream          = "PARTIAL_STREAM"
	outcomeAmbiguous              = "AMBIGUOUS"
	outcomeCancelled              = "CANCELLED"
	outcomeFailedBeforeFirstToken = "FAILED_BEFORE_FIRST_TOKEN"

	// unsupportedOperationCode is the Bifrost error code of the
	// allowed-requests gate, which refuses a request before dispatch.
	unsupportedOperationCode = "unsupported_operation"
)

// setDispatchIdentityHeaders publishes the trusted identity of one dispatch
// through Bifrost's request-scoped extra headers. The provider sees the same
// values as the Controller admission and the usage event. An incoming header
// with either name is replaced, so a caller cannot choose the upstream
// identity.
func setDispatchIdentityHeaders(ctx *schemas.BifrostContext, requestID string, attemptNo int) {
	headers, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	trusted := make(map[string][]string, len(headers)+2)
	for name, values := range headers {
		if strings.EqualFold(name, requestIDHeader) || strings.EqualFold(name, attemptHeader) {
			continue
		}
		trusted[name] = values
	}
	trusted[requestIDHeader] = []string{requestID}
	trusted[attemptHeader] = []string{strconv.Itoa(attemptNo)}
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, trusted)
}

// The classes of a failure, as the Controller knows them.
const (
	classTimeout        = "timeout"
	classRateLimited    = "rate_limited"
	classAuth           = "auth"
	classInvalidRequest = "invalid_request"
	classProviderError  = "provider_error"
	classNetwork        = "network"
	classUnknown        = "unknown"
	// classCancelled is not a class the Controller knows: a cancellation is
	// reported by its outcome, and no failure class applies to it. The class
	// is only used inside this package to tell the cancellation apart.
	classCancelled = "cancelled"
)

// reportUsage records the usage event of one provider attempt in the durable
// spool. It never sends the event to the Controller: the background flusher is
// the only sender, so a Controller outage cannot delay the completed inference
// response.
//
// The callback is complete only when the event is a durable pending record. A
// commit failure leaves the reservation uncertain and never falls through to a
// network delivery. If the durable spool is disabled, the event is not sent:
// production startup requires the spool instead of silently using memory.
func (p *Plugin) reportUsage(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil || v.provider == "" || !v.admitted {
		return
	}
	if notDispatched(bifrostErr) {
		p.releaseReservation(ctx)
		return
	}

	streamEnd, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool)
	streaming := isStreamingRequest(ctx, resp)
	attemptNo := attempt(ctx)
	if streaming && bifrostErr == nil && hasStreamChunk(resp) {
		v.stream.markChunk(attemptNo)
	}
	if streaming && !streamEnd && bifrostErr == nil {
		return
	}
	prompt, completion := extractUsage(resp)

	if !v.usage.claim(attemptNo) {
		return
	}

	report := usageEvent{
		RequestID:   requestID(ctx, v),
		Attempt:     attemptNo,
		AttemptID:   v.attemptID,
		Provider:    string(v.provider),
		Model:       v.model,
		RouteSource: "controller",
		Source:      "bifrost.quota_decision",
		DecisionID:  v.decisionID,
		LatencyMS:   time.Since(v.started).Milliseconds(),
	}
	if prompt != nil {
		report.InputTokens = prompt
		report.InputProvenance = "provider_reported"
		report.OutputTokens = completion
		report.OutputProvenance = "provider_reported"
	}
	outcome, streamState, class := classify(bifrostErr, streamEnd, v.stream.startedFor(attemptNo))
	report.Outcome = outcome
	report.StreamState = streamState
	report.ErrorClass = class

	if p.outbox == nil {
		// Directly constructed plugins are used by tests. Production Init
		// always creates the durable spool and rejects memory-only delivery.
		outcome := p.deliverUsage(context.Background(), report)
		delivered := outcome == usageDelivered || outcome == usageDuplicate
		terminal := outcome == usageTerminal
		v.usage.record(attemptNo, delivered, terminal)
		ctx.SetValue(usageDeliveryKey{}, usageDelivery{Delivered: delivered, Terminal: terminal})
		return
	}

	var name string
	var err error
	if v.reservation != "" {
		// The crash point of the proof of the crash matrix: the attempt
		// reached the provider and the arming of the reservation was
		// confirmed, and the terminal event of the attempt is not on the disk
		// yet. The outcome of the attempt is unknown, so a crash here leaves
		// exactly one ambiguous event, and the provider is never called again
		// for the attempt.
		crashPoint(crashAfterArming)
		name, err = p.outbox.commit(v.reservation, report)
	} else {
		name, err = p.outbox.store(report)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "quota-decision: usage event request_id=%s attempt=%d was not durably spooled: %v\n", report.RequestID, attemptNo, err)
		if name == "" && v.reservation != "" {
			if markErr := p.outbox.markCommitFailed(v.reservation, err); markErr != nil {
				fmt.Fprintf(os.Stderr, "quota-decision: reservation %s could not be marked uncertain: %v\n", v.reservation, markErr)
			}
		}
		v.usage.record(attemptNo, false, false)
		ctx.SetValue(usageDeliveryKey{}, usageDelivery{})
		return
	}
	v.reservation = ""
	v.usage.record(attemptNo, false, false)
	ctx.SetValue(usageDeliveryKey{}, usageDelivery{})
	p.kickFlusher()
}

// notDispatched reports whether Bifrost refused the attempt before it could
// reach a provider: the allowed-requests gate returns unsupported_operation
// without an HTTP status, so no upstream call happened and there is no usage
// to report.
func notDispatched(err *schemas.BifrostError) bool {
	if err == nil || err.StatusCode != nil || err.Error == nil || err.Error.Code == nil {
		return false
	}
	return *err.Error.Code == unsupportedOperationCode
}

// classify says how an attempt ended.
//
// The outcome tells the Controller whether the provider may have served the
// request. A failure of the transport after the dispatch leaves that unknown:
// the provider may have worked on the request and billed it, and the tokens
// may have been produced and lost with the connection. Such a failure is
// ambiguous, and it is never reported as a failure before the first token,
// which would claim that the provider served nothing.
//
// A refusal of the request proves that the provider did not work on it: the
// request was rejected before any work, so the attempt is a failure before the
// first token. Not every answer is such a refusal. A server error of the
// provider is an answer of a request that the provider may have worked on
// already, so it proves nothing about the spend of the attempt and stays
// ambiguous. A cancellation is a cancellation: the caller stopped the attempt.
//
// The outcome and the stream state are independent. The outcome says why the
// attempt ended; the stream state says whether a complete stream, an
// interrupted stream or no stream reached the caller. A terminal indicator by
// itself does not prove that a chunk was delivered.
func classify(err *schemas.BifrostError, streamEnd bool, streamStarted bool) (outcome string, streamState string, class string) {
	if err == nil {
		if streamEnd {
			return outcomeSuccess, "complete", ""
		}
		return outcomeSuccess, "not_streamed", ""
	}
	streamState = "not_streamed"
	if streamStarted {
		streamState = "interrupted"
	}
	switch errorClass(err) {
	case classCancelled:
		// The caller stopped the attempt: no failure class applies to it.
		return outcomeCancelled, streamState, ""
	case classTimeout:
		// The provider did not answer in time. It may have worked on the
		// request before the deadline, so the attempt is a maybe and not a
		// failure.
		return outcomeAmbiguous, streamState, reportedClass(err)
	case classNetwork:
		// The transport broke after the request was dispatched. A broken
		// connection after the first stream chunk interrupted an answer the
		// provider had already started. A network failure before that chunk is
		// only a maybe: the request type alone is not proof of delivery.
		if streamStarted {
			return outcomePartialStream, streamState, reportedClass(err)
		}
		return outcomeAmbiguous, streamState, reportedClass(err)
	}
	if refusedBeforeWork(err) {
		// The provider refused the request with a client error. It answered
		// with an error instead of with an answer, so nothing was streamed
		// and the attempt produced no token.
		return outcomeFailedBeforeFirstToken, streamState, reportedClass(err)
	}
	if streamStarted && errorClass(err) == classUnknown {
		// The provider answered and the answer stopped in the middle, and
		// nothing in the failure says more about it.
		return outcomePartialStream, streamState, reportedClass(err)
	}
	// Nothing in the failure proves that the provider did not work on the
	// request, so the attempt stays a maybe.
	return outcomeAmbiguous, streamState, reportedClass(err)
}

// errorClass names the failure of an attempt.
//
// The wire type of the error is read from the field the layer that produced
// it stamped: Bifrost puts the type of a transport failure into the nested
// error field and the type of a provider error into the outer one. The type
// is what tells a failure of the transport apart from an answer of the
// provider, because both carry a status.
func errorClass(err *schemas.BifrostError) string {
	if err == nil {
		return ""
	}
	kind := wireType(err)
	switch {
	case kind == schemas.RequestTimedOut || kind == "provider_timeout":
		return classTimeout
	case kind == schemas.ProviderConnectionFailed || strings.Contains(kind, "connection") || strings.Contains(kind, "network"):
		return classNetwork
	case kind == schemas.RequestCancelled || kind == "caller_cancelled":
		return classCancelled
	case kind == schemas.RequestDropped || kind == "bifrost_dropped":
		return classUnknown
	case err.StatusCode != nil && *err.StatusCode == http.StatusTooManyRequests:
		return classRateLimited
	case err.StatusCode != nil && (*err.StatusCode == http.StatusUnauthorized || *err.StatusCode == http.StatusForbidden):
		return classAuth
	case err.StatusCode != nil && *err.StatusCode == http.StatusGatewayTimeout:
		return classTimeout
	case err.StatusCode != nil && *err.StatusCode >= http.StatusInternalServerError:
		return classProviderError
	case err.StatusCode != nil && *err.StatusCode >= http.StatusBadRequest:
		return classInvalidRequest
	default:
		return classUnknown
	}
}

// reportedClass is the class the Controller is told about. A cancellation has
// no class: the outcome carries it.
func reportedClass(err *schemas.BifrostError) string {
	class := errorClass(err)
	if class == classCancelled {
		return ""
	}
	return class
}

// provenRefusalStatuses are the answers of a provider that prove the provider
// refused the request before it did any work on it.
//
// An HTTP status alone is not such a proof. A provider may answer a request
// it already started to work on, so every status that is not named here stays
// ambiguous: an accounting that claims the provider served nothing without a
// contract behind it hides the spend of an attempt that really happened.
//
// The list holds the statuses of the contract of the provider of the spike, an
// OpenAI compatible provider (CommandCode), which rejects a request before it
// reaches the model:
//   - 400: the request is malformed and is rejected on the way in;
//   - 401 and 403: the credential is rejected before the request is served.
//
// Every other client error says nothing about the work of the provider. That
// includes 429: the documentation of the provider calls the answer a rate
// limit of the upstream and asks for a retry with a backoff, but it does not
// say that the request was refused before it was billed, so a rate limit
// stays ambiguous until the provider documents that it is not. It also
// includes 408, 409, 499 and the like, and every server error may follow work
// that was already done.
var provenRefusalStatuses = map[int]bool{
	http.StatusBadRequest:   true,
	http.StatusUnauthorized: true,
	http.StatusForbidden:    true,
}

// refusedBeforeWork reports whether the failure proves that the provider did
// not work on the request.
//
// A proven refusal is a failure before the first token: the provider
// answered with an error instead of with an answer, so nothing was streamed
// and the attempt produced no token. Everything else is a maybe, and a maybe
// is reported as ambiguous.
func refusedBeforeWork(err *schemas.BifrostError) bool {
	if err == nil || err.StatusCode == nil {
		return false
	}
	return provenRefusalStatuses[*err.StatusCode]
}

// wireType is the type of the error as the layer that produced it stamped it.
func wireType(err *schemas.BifrostError) string {
	if err.Error != nil && err.Error.Type != nil && *err.Error.Type != "" {
		return strings.ToLower(*err.Error.Type)
	}
	if err.Type != nil && *err.Type != "" {
		return strings.ToLower(*err.Type)
	}
	return ""
}

// isStreamingRequest reports whether the attempt belongs to a streaming
// request. The event records the end of the stream and its interruption even
// when the provider reported no counts.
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

// hasStreamChunk reports whether the callback carries an actual stream event.
// An error callback and a terminal marker are not chunks by themselves.
func hasStreamChunk(resp *schemas.BifrostResponse) bool {
	if resp == nil {
		return false
	}
	if resp.ResponsesStreamResponse != nil {
		return true
	}
	return resp.ChatResponse != nil && strings.Contains(resp.ChatResponse.Object, ".chunk")
}

// extractUsage reads the token counts of the provider out of the response.
// The Chat Completions and the Responses shapes carry them in different
// places, and a stream carries them in the response that ends the stream.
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

// requestID is the identity of the request for the usage report: the one
// Bifrost supplies, or a generated one that is fixed for the lifetime of the
// request. The Controller correlates the attempts of one request by it.
func requestID(ctx *schemas.BifrostContext, v *resolved) string {
	if id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string); id != "" {
		return id
	}
	return v.requestID
}

// attempt is the number of the provider attempt inside the request.
func attempt(ctx *schemas.BifrostContext) int {
	n, _ := ctx.Value(schemas.BifrostContextKeyNumberOfRetries).(int)
	return n + 1
}

// requestIdentity is the identity of the request when Bifrost does not
// supply one. The fallback is not regenerated per attempt: the Controller
// correlates the attempts of one request by their identity.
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
