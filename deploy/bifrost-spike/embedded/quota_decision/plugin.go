// Package quota_decision embeds the quota-router request-scoped enforcement hook
// directly in the Bifrost HTTP gateway. It is built into the gateway binary; no
// dynamic .so plugin is loaded.
package quota_decision

import (
	"errors"
	"fmt"
	"net/http"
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
	started   time.Time
	err       *schemas.BifrostError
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
func (p *Plugin) Cleanup() error  { return nil }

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
	if !strings.HasPrefix(string(provider), p.cfg.ProviderPrefix) {
		ctx.SetValue(resolvedKey{}, &resolved{err: deny(fmt.Sprintf("decision provider %q is outside the managed provider prefix", provider))})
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

	attemptID := uuid.NewString()
	if err := p.admit(ctx, decisionID, sessionID, attemptID); err != nil {
		status := http.StatusServiceUnavailable
		var af admissionFailure
		if errors.As(err, &af) && af.statusCode != 0 {
			status = af.statusCode
		}
		ctx.SetValue(resolvedKey{}, &resolved{err: denyStatus(err.Error(), status)})
		return nil
	}

	ctx.SetValue(resolvedKey{}, &resolved{
		provider: provider, model: model, decisionID: decisionID, sessionID: sessionID,
		attemptID: attemptID, requestID: requestIdentity(ctx, decisionID), started: time.Now(),
	})
	req.SetProvider(provider)
	req.SetModel(model)
	req.SetFallbacks(nil)
	return nil
}

// PreLLMHook refuses every request that is not the request the decision bound:
// a fallback, a retry and a request whose provider or model changed after the
// decision all stop here, before the dispatch.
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

// PostLLMHook reports the usage of the attempt that just ended.
func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.reportUsage(ctx, resp, bifrostErr)
	return resp, bifrostErr, nil
}
