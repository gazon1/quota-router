package quota_decision

import (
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
	outcomeSuccess                = "SUCCESS"
	outcomePartialStream          = "PARTIAL_STREAM"
	outcomeAmbiguous              = "AMBIGUOUS"
	outcomeCancelled              = "CANCELLED"
	outcomeFailedBeforeFirstToken = "FAILED_BEFORE_FIRST_TOKEN"
)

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

// reportUsage sends the usage event of one provider attempt to the Controller.
//
// The delivery contract of an event is explicit:
//   - an acknowledged delivery is a 2xx answer of the usage endpoint;
//   - a retryable failure (a network error, 429 or 5xx) is retried a bounded
//     number of times with the same request id, the same attempt and the same
//     payload, so the Controller can deduplicate it;
//   - a duplicate (409) is a success of the accounting: the Controller
//     already holds that (request_id, attempt), so the event leaves the spool
//     and the attempt is on record;
//   - a terminal failure (any other non-2xx status, or a delivery that ran
//     out of attempts) is never reported as delivered. The event moves into
//     the dead letter of the spool with the reason of the refusal: the only
//     copy of the event is not destroyed and the loss stays visible.
//
// Every provider attempt produces an event. Missing provider usage leaves the
// token counts and their provenance out of the event; it does not suppress the
// attempt and does not become a zero. A stream attempt and a failed attempt
// carry the same kind of information: their outcome and stream state describe
// what happened even when the provider reported no counts.
//
// The delivery runs on its own bounded timeout and not on the context of the
// inference, so a cancelled request still reports the usage that the provider
// already produced. The retries share one deadline, so the wait of the
// callback does not grow with the number of the attempts. The spool keeps the
// event until the Controller accepts it, so a Controller that is down does
// not turn the event into a loss; the Controller stays the only owner of the
// quota truth.
func (p *Plugin) reportUsage(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	if p.cfg.UsageURL == "" {
		return
	}
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil || v.provider == "" {
		return
	}
	if !v.admitted {
		// The attempt never reached a provider: the request was refused before
		// the dispatch. There is no attempt to report, and a report of an
		// attempt that never happened is a spend nobody made.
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

	// The attempt is reserved before the delivery starts: two concurrent
	// callbacks for the same attempt must not both post the event. The state
	// of the delivery belongs to the request, so the reservation needs no
	// global lock.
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

	// The event replaces the reservation of the attempt: the reservation was
	// written to the durable spool before the dispatch, so a gateway that
	// dies here does not lose the attempt and a Controller that is down does
	// not turn it into a loss.
	//
	// The name of the event is used even when the commit reports an error:
	// the event is on the disk as soon as it is written, and an event that is
	// not in the state of the spool is an event nobody delivers. A spool that
	// refuses the event is an alert: the delivery still happens, but the
	// event is not durable.
	spooled := ""
	if p.outbox != nil {
		name, err := "", error(nil)
		if v.reservation != "" {
			name, err = p.outbox.commit(v.reservation, report)
			if err == nil {
				v.reservation = ""
			}
		} else {
			name, err = p.outbox.store(report)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "quota-decision: usage event request_id=%s attempt=%d was not spooled: %v\n",
				report.RequestID, attemptNo, err)
		}
		if name != "" {
			spooled = name
		}
	}

	deliveryOutcome := p.deliverUsage(report)
	// A duplicate is a success for the accounting: the Controller already
	// holds the event, so the attempt is on record and nothing was lost. It
	// is not a fresh acknowledgement, and the delivery says so.
	delivered := deliveryOutcome == usageDelivered || deliveryOutcome == usageDuplicate
	terminal := deliveryOutcome == usageTerminal
	if p.outbox != nil && spooled != "" {
		switch deliveryOutcome {
		case usageDelivered, usageDuplicate:
			// The event is on record: it leaves the spool.
			if err := p.outbox.remove(spooled); err != nil {
				fmt.Fprintf(os.Stderr, "quota-decision: %v\n", err)
			}
		case usageTerminal:
			// The event will never be accepted. It leaves the pending state
			// but stays on the disk as a dead letter with the reason of the
			// refusal: a refusal is not a license to destroy the only copy.
			reason := fmt.Sprintf("usage event request_id=%s attempt=%d was refused by the controller", report.RequestID, attemptNo)
			if err := p.outbox.deadLetter(spooled, reason); err != nil {
				fmt.Fprintf(os.Stderr, "quota-decision: %v\n", err)
			}
			fmt.Fprintf(os.Stderr, "quota-decision: %s\n", reason)
		case usageRetryable:
			// The event stays in the spool: the background retry delivers
			// it when the Controller answers again.
		}
	}
	v.usage.record(attemptNo, delivered, terminal)
	if !delivered {
		// A lost report must not look like a delivered one: the attempt stays
		// unrecorded on the Controller side and the loss is visible in the
		// gateway log instead of being silently dropped.
		fmt.Fprintf(os.Stderr, "quota-decision: usage report for request_id=%s attempt=%d was not delivered (terminal=%v)\n",
			report.RequestID, attemptNo, terminal)
	}
	ctx.SetValue(usageDeliveryKey{}, usageDelivery{Delivered: delivered, Terminal: terminal})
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
