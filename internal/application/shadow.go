package application

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// ShadowRecorder persists shadow evaluations: the hypothetical results of the
// routing policy, kept apart from the live decisions.
type ShadowRecorder interface {
	SaveShadowDecision(ctx context.Context, r store.ShadowDecisionRecord) error
}

// shadowWriteTimeout bounds the shadow write. The shadow branch is
// best-effort by contract: a slow or failing store must not hold a live route
// open, so the write gets a deadline of its own and its failure is logged.
const shadowWriteTimeout = 2 * time.Second

// evaluateShadow re-evaluates the routing policy on a branch of its own and
// persists the hypothetical result next to the live decision.
//
// The branch is read-only with respect to live routing. It reuses the same
// request and the same state snapshot the live decision was made from, calls no
// provider, polls no quota, probes no health and touches no affinity: the
// selector is a pure function of (request, state), so evaluating it again
// cannot change what the live decision saw. Nothing here writes the affinity
// pin, a cooldown, a health state or a quota snapshot.
//
// The write is best-effort. A shadow failure is logged and never fails, delays
// materially, or changes the live route.
func (s *RouteService) evaluateShadow(ctx context.Context, req routing.RouteRequest, live routing.Decision, state routing.SelectState) {
	if !s.cfg.Shadow.Enabled || s.shadow == nil {
		return
	}
	// The same selector, the same request, the same snapshot: the suggestion is
	// a second evaluation of the one policy, not a second policy.
	suggestion := s.selector.Select(req, state)
	payload, err := json.Marshal(suggestion)
	if err != nil {
		s.logShadow("encode shadow evaluation", err)
		return
	}
	snapshotAt := state.Now
	s.saveShadow(ctx, store.ShadowDecisionRecord{
		ShadowID:          shadowID(live.DecisionID),
		DecisionID:        live.DecisionID,
		SessionID:         req.SessionID,
		PolicyVersion:     suggestion.PolicyVersion,
		ConfigFingerprint: routing.ConfigFingerprint(s.selector.Catalogue),
		TaskClass:         string(req.TaskClass),
		RequestedAlias:    requestedAlias(req),
		RequestedProvider: requestedProvider(req),
		SuggestedAlias:    suggestion.SelectedAlias,
		SuggestedProvider: suggestion.SelectedProvider,
		LiveAlias:         live.SelectedAlias,
		LiveProvider:      live.SelectedProvider,
		ReasonCode:        string(suggestion.SelectedReasonCode),
		Reason:            suggestion.SelectedReason,
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshotAt,
		Payload:           string(payload),
		CreatedAt:         time.Now().UTC(),
	})
}

// recordShadowUnavailable records an evaluation that could not be made.
//
// It happens when the state snapshot the live decision needs could not be
// obtained: no consistent snapshot means no comparable suggestion, so the
// evaluation is stored as unavailable with its reason rather than compared
// against decisions made from unrelated state.
func (s *RouteService) recordShadowUnavailable(ctx context.Context, req routing.RouteRequest, reason string) {
	if !s.cfg.Shadow.Enabled || s.shadow == nil || req.SessionID == "" {
		return
	}
	payload, err := json.Marshal(map[string]string{"status": store.ShadowStatusUnavailable, "reason": reason})
	if err != nil {
		s.logShadow("encode shadow evaluation", err)
		return
	}
	s.saveShadow(ctx, store.ShadowDecisionRecord{
		ShadowID:          "shadow-unavailable-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		SessionID:         req.SessionID,
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: routing.ConfigFingerprint(s.selector.Catalogue),
		TaskClass:         string(req.TaskClass),
		Status:            store.ShadowStatusUnavailable,
		StatusReason:      reason,
		Payload:           string(payload),
		CreatedAt:         time.Now().UTC(),
	})
}

// saveShadow writes one evaluation. A failure is a diagnostic, never a
// routing error: the live route has already been decided by the time this
// runs, and a shadow record that cannot be stored must not undo it.
func (s *RouteService) saveShadow(ctx context.Context, rec store.ShadowDecisionRecord) {
	writeCtx, cancel := context.WithTimeout(ctx, shadowWriteTimeout)
	defer cancel()
	if err := s.shadow.SaveShadowDecision(writeCtx, rec); err != nil {
		s.logShadow("store shadow evaluation", err)
	}
}

// logShadow surfaces a shadow failure in the operational log. The shadow
// branch has no other channel: its failures must be visible without touching
// the live route.
func (s *RouteService) logShadow(msg string, err error) {
	if s.log == nil {
		return
	}
	s.log.Error("shadow evaluation failed", "error", err, "detail", msg)
}

// shadowID names an evaluation apart from the decision it belongs to, so a
// shadow record is never mistaken for a live one in storage, logs or reports.
func shadowID(decisionID string) string {
	if decisionID == "" {
		return "shadow-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "shadow-" + decisionID
}
