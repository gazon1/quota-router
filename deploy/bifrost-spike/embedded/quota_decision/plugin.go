// Package quota_decision embeds the quota-router request-scoped enforcement hook
// directly in the Bifrost HTTP gateway. It is built into the gateway binary; no
// dynamic .so plugin is loaded.
package quota_decision

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	PluginName = "quota-decision"
	// defaultDecisionHeader and defaultSessionHeader are the identity headers
	// of a request. The Codex Router hook sends them and the gateway reads
	// them, so the two sides of the hop share one contract.
	//
	// The names are short on purpose. The Codex Router forwards the headers
	// of a request to a generic provider and refuses every header whose name
	// carries a session, token, key or credential word: a transport name that
	// mentions the session would be rejected before the gateway ever sees it.
	defaultDecisionHeader = "x-qr-did"
	defaultSessionHeader  = "x-qr-sid"
)

// Plugin is the embedded hook of the gateway. It resolves the decision of the
// Go Controller for every request, binds the request to the deployment that
// the decision selected and reports the usage of every provider attempt.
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
	// outbox is the durable spool of the usage events. It is nil when the
	// configuration names no spool directory, and then a lost event stays a
	// loss.
	outbox *usageOutbox
	// flushStop ends the background retry of the spooled events, and
	// flushDone reports that it ended.
	flushStop   chan struct{}
	flushDone   chan struct{}
	flushWake   chan struct{}
	flushCtx    context.Context
	flushCancel context.CancelFunc
	cleanupOnce sync.Once
	cleanupErr  error
}

// resolved is the state of one request: the decision the Controller issued
// for it and the state of the usage events of its attempts.
type resolved struct {
	provider   schemas.ModelProvider
	model      string
	decisionID string
	sessionID  string
	attemptID  string
	// requestID is the identity of the request for the usage report. It is
	// fixed when the decision is resolved, so every attempt of the same
	// request carries the same identity.
	requestID string
	// reservation is the file of the durable spool that holds the promise of
	// the report of the attempt. The reservation is written before the
	// dispatch, so a gateway that dies between the dispatch and the report
	// still leaves a trace of the attempt on the disk. It is empty when the
	// attempt was already reported or when it never happened.
	reservation string
	// admitted says that the attempt was allowed to reach a provider. The
	// reservation and the admission happen in the hook that runs right before
	// the dispatch, so an attempt that never reached a provider has neither
	// a reservation nor a usage event: the report of an attempt that never
	// happened is a spend nobody made.
	admitted bool
	started  time.Time
	err      *schemas.BifrostError
	// usage is the state of the delivery of the usage events of the attempts
	// of this request. It lives with the request, so two concurrent callbacks
	// of the same request share it without a global lock.
	usage deliveryState
	// stream records whether an attempt actually delivered a stream chunk.
	// The request type alone only says that streaming was requested.
	stream streamLifecycle
}

type resolvedKey struct{}

// streamLifecycle is the request-scoped record of actual stream delivery. It
// is keyed by attempt so a terminal callback cannot borrow the start of a
// different attempt.
type streamLifecycle struct {
	mu      sync.Mutex
	started map[int]bool
}

func (s *streamLifecycle) markChunk(attemptNo int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started == nil {
		s.started = map[int]bool{}
	}
	s.started[attemptNo] = true
}

func (s *streamLifecycle) startedFor(attemptNo int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started[attemptNo]
}

func (p *Plugin) GetName() string { return PluginName }

// Cleanup ends the background retry of the spooled events. The spool itself
// stays on disk: the events it holds are the pending events of the next run
// of the gateway.
func (p *Plugin) Cleanup() error {
	p.cleanupOnce.Do(func() {
		if p.flushCancel != nil {
			p.flushCancel()
		}
		if p.flushStop != nil {
			close(p.flushStop)
		}
		if p.flushDone != nil {
			timer := time.NewTimer(outboxShutdownTimeout)
			defer timer.Stop()
			select {
			case <-p.flushDone:
			case <-timer.C:
				p.cleanupErr = fmt.Errorf("usage outbox flusher did not stop within %v", outboxShutdownTimeout)
			}
		}
	})
	return p.cleanupErr
}

// manages reports whether a provider instance is one of the instances the
// deployment manages. The decision of the Controller names the instance, and
// the instance is one of the projected ones or the decision is refused: the
// gateway never dispatches to a provider the deployment did not name.
func (p *Plugin) manages(provider schemas.ModelProvider) bool {
	for _, name := range p.cfg.ProviderInstances {
		if name == string(provider) {
			return true
		}
	}
	return false
}

func (p *Plugin) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

// PreRequestHook resolves the decision of the request, consumes it and binds
// the request to the deployment the decision selected. A request that carries
// no decision, or one that carries a decision the Controller does not
// confirm, never reaches a provider.
//
// The decision is one-shot: it is consumed by the Controller before the
// dispatch, so a replayed decision and the loser of a race are refused before
// any provider is called. The consumption is the only write of the request,
// and it happens after the identity and the freshness of the decision are
// checked, so a decision that could never be dispatched is not burned.
func (p *Plugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if v, _ := ctx.Value(resolvedKey{}).(*resolved); v != nil {
		if v.err != nil {
			return nil
		}
		req.SetProvider(v.provider)
		req.SetModel(v.model)
		req.SetFallbacks(nil)
		return nil
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	decisionID := strings.TrimSpace(headers[p.cfg.DecisionHeader])
	sessionID := strings.TrimSpace(headers[p.cfg.SessionHeader])
	if decisionID == "" || sessionID == "" {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny("missing quota decision identity")})
		return nil
	}

	doc, err := p.fetch(ctx, decisionID, sessionID)
	if err != nil {
		status := http.StatusForbidden
		var cf controllerFailure
		if errors.As(err, &cf) && cf.statusCode != 0 {
			status = cf.statusCode
		}
		ctx.SetValue(resolvedKey{}, &resolved{err: denyStatus(err.Error(), status)})
		return nil
	}
	provider, model, err := parseDeployment(doc.ChosenDeployment)
	if err != nil {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(err.Error())})
		return nil
	}
	if !p.manages(provider) {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(fmt.Sprintf("decision provider %q is not a managed provider instance", provider))})
		return nil
	}
	// The decision is consumed before the dispatch. The answer of the
	// Controller carries the authoritative deployment, so the request is bound
	// to the deployment that was consumed and not to the reading of the
	// decision document. A refusal of the consumption - a replay, the loser of
	// a race or an ambiguous answer - stops the request here, before any
	// provider is called.
	consumed, err := p.consume(ctx, decisionID, sessionID)
	if err != nil {
		status := http.StatusForbidden
		var cf controllerFailure
		if errors.As(err, &cf) && cf.statusCode != 0 {
			status = cf.statusCode
		}
		ctx.SetValue(resolvedKey{}, &resolved{err: denyStatus(err.Error(), status)})
		return nil
	}
	if consumed.SelectedDeployment != doc.ChosenDeployment {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny("the consumed deployment is not the deployment of the decision")})
		return nil
	}

	// The identity of the attempt is generated before the dispatch: the
	// Controller charges the daily request budget of the account with it,
	// and the usage of the attempt carries it back, so the charge of the
	// attempt and the usage of the attempt meet in one record.
	attemptID := uuid.NewString()
	state := &resolved{
		provider: provider, model: model, decisionID: decisionID, sessionID: sessionID,
		attemptID: attemptID, requestID: requestIdentity(ctx, decisionID), started: time.Now(),
	}
	ctx.SetValue(resolvedKey{}, state)
	req.SetProvider(provider)
	req.SetModel(model)
	req.SetFallbacks(nil)
	return nil
}

// PreLLMHook is the last gate before the dispatch: it refuses every request
// that is not the request the decision bound and it reserves the attempt in
// the durable spool before the provider is called.
//
// The reservation and the admission of the attempt happen here, right before
// the dispatch, and not in the hook of the request: a request that is refused
// before the dispatch - by the governance of the gateway, by the budget of the
// Controller or by the spool itself - never leaves a reservation behind. A
// reservation that survives a crash is an attempt that may have reached a
// provider, and an attempt that never reached a provider must never be
// reported to the Controller as one.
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
	if v.admitted {
		// The attempt of this request was already admitted. A second attempt is
		// a retry or a fallback, and both are refused: one decision never
		// spends two attempts.
		return req, shortCircuit("the attempt was already admitted"), nil
	}
	provider, model, fallbacks := req.GetRequestFields()
	if provider != v.provider || model != v.model || len(fallbacks) != 0 {
		return req, shortCircuit("request is not bound to the Go decision"), nil
	}
	attemptNo := attempt(ctx)
	setDispatchIdentityHeaders(ctx, v.requestID, attemptNo)

	// The attempt is reserved before the dispatch. The reservation is durable
	// and it takes a place in the bound of the spool, so an attempt that
	// cannot be recorded is never dispatched: a request that nobody accounts
	// for is worse than a request that was refused.
	if p.outbox != nil && p.cfg.UsageURL != "" {
		name, err := p.outbox.reserve(usageEvent{
			RequestID:  v.requestID,
			Attempt:    attemptNo,
			AttemptID:  v.attemptID,
			Provider:   string(v.provider),
			Model:      v.model,
			DecisionID: v.decisionID,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "quota-decision: the attempt of request %s was not reserved: %v\n", v.requestID, err)
			v.err = deny(fmt.Sprintf("the usage spool cannot hold the attempt: %v", err))
			return req, &schemas.LLMPluginShortCircuit{Error: v.err}, nil
		}
		v.reservation = name
	}

	// The daily request budget of the account is charged before the dispatch.
	// The Controller owns the budget, so the gateway only asks for the
	// admission of the attempt it is about to make. The charge happens after
	// the reservation of the attempt: a request that cannot be recorded is
	// never dispatched, and a request that is refused by the budget never
	// consumes it. A successful admission stays charged when the durable
	// arming below fails: the ledger counts admitted attempts, not provider
	// calls, and it has no compensating undo. This is the documented policy.
	//
	// The admission and the usage telemetry are two streams, and they are
	// not in a one-to-one relation: an attempt that was admitted and never
	// dispatched is charged and has no usage event, because it never
	// reached a provider. The contract of the two streams is written down in
	// docs/bifrost-admission-usage-contract-adr.md, and no claim of this
	// code may say that every admission has a usage record.
	if err := p.admit(ctx, v.decisionID, v.sessionID, v.attemptID, v.requestID, attemptNo); err != nil {
		status := http.StatusServiceUnavailable
		var af admissionFailure
		if errors.As(err, &af) && af.statusCode != 0 {
			status = af.statusCode
		}
		// The request never reached a provider: the reservation of the attempt
		// is dropped, so the spool does not report an attempt that did not
		// happen.
		p.releaseReservation(ctx)
		v.err = denyStatus(err.Error(), status)
		return req, &schemas.LLMPluginShortCircuit{Error: v.err}, nil
	}

	// The crash point of the proof of the crash matrix: the attempt was
	// admitted and the reservation of the attempt is not armed yet. A crash
	// here leaves an attempt that never reached a provider, so the recovery
	// of the spool drops its reservation instead of reporting an attempt
	// that did not happen.
	crashPoint(crashAfterAdmission)

	// The reservation is armed: the attempt is about to reach a provider, and
	// a crash from here leaves an attempt with an unknown outcome. The arming
	// is durable, so a gateway that dies after the dispatch still knows that
	// the attempt may have reached the provider. An attempt that is not armed
	// is an attempt that never reached one, and the recovery drops it instead
	// of reporting it.
	if v.reservation != "" {
		if err := p.outbox.arm(v.reservation); err != nil {
			fmt.Fprintf(os.Stderr, "quota-decision: the attempt of request %s was not armed: %v\n", v.requestID, err)
			// The attempt is not dispatched: a dispatch without the proof of
			// the dispatch loses the attempt in a crash. A failed arming that
			// may have replaced the file is kept as an uncertain reservation,
			// never as an ambiguous usage event. The admission already granted
			// by the Controller stays charged: admission is the budget unit.
			p.releaseReservation(ctx)
			v.err = deny(fmt.Sprintf("the usage spool cannot arm the attempt: %v (the Controller's admission policy may count the admitted attempt even though it was not dispatched)", err))
			return req, &schemas.LLMPluginShortCircuit{Error: v.err}, nil
		}
	}
	v.admitted = true
	return req, nil, nil
}

// releaseAttempts is the number of times the release of a reservation is
// tried before the error is left to the operator. A failure of the file
// system is often a moment, not a state, and the release of an attempt
// that never happened must not wait for the restart of the gateway.
const releaseAttempts = 3

// releaseReservation drops the reservation of an attempt that never reached
// a provider. The request was refused before the dispatch, so there is no
// attempt to report and the reservation must not stay in the spool.
//
// The release is retried, and a release that did not finish keeps the
// identity of the reservation: a reservation that is forgotten here comes
// back after the restart of the gateway as an attempt with an unknown
// outcome, and the attempt never happened. The error stays visible instead.
func (p *Plugin) releaseReservation(ctx *schemas.BifrostContext) {
	if p.outbox == nil {
		return
	}
	v, _ := ctx.Value(resolvedKey{}).(*resolved)
	if v == nil || v.reservation == "" {
		return
	}
	var err error
	for attempt := 0; attempt < releaseAttempts; attempt++ {
		if err = p.outbox.release(v.reservation); err == nil {
			v.reservation = ""
			return
		}
	}
	// The reservation stays: the identity of the attempt is kept, so the
	// next release of the request tries again, and the error is visible in
	// the log and in the state of the spool.
	fmt.Fprintf(os.Stderr, "quota-decision: the reservation %s of an attempt that never reached a provider could not be released: %v\n", v.reservation, err)
}

// PostLLMHook reports the usage of the attempt that just ended.
func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.reportUsage(ctx, resp, bifrostErr)
	return resp, bifrostErr, nil
}
