// The durable consumption of a routing decision.
//
// A request-scoped decision may serve exactly one dispatch. The gateway that
// enforces the decision cannot keep that promise in its own memory: a
// restarted gateway forgets every claim, and two gateway replicas keep two
// independent lists. The record therefore lives in the controller database,
// where the decision id is the primary key of the consumption row. The
// database itself refuses the second consumption, so the single-winner
// guarantee does not depend on the memory of one process.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gazon1/quota-router/internal/store/sqlc"
)

// ErrDecisionNotFound reports that no decision of this id belongs to this
// session. A decision of another session reads exactly like an unknown
// decision: the caller learns nothing about it.
var ErrDecisionNotFound = errors.New("routing decision: not found for this session")

// ErrDecisionConsumed reports that the decision was already consumed. The
// loser of a race learns this, and so does a replay of an earlier dispatch.
var ErrDecisionConsumed = errors.New("routing decision: already consumed")

// ErrDecisionStale reports that the decision is too old to be used. A stale
// decision cannot be consumed at all, so it never reaches the provider.
var ErrDecisionStale = errors.New("routing decision: stale")

// ErrDecisionNoDeployment reports that the decision names no deployment
// identity. Such a decision cannot be enforced by the gateway, so it is not
// consumed: consuming it would burn a decision nobody could use.
var ErrDecisionNoDeployment = errors.New("routing decision: no deployment identity")

// DefaultDecisionMaxAge is the freshness window of a decision when the caller
// names none. It matches the window the alias handoff hands to the gateway.
const DefaultDecisionMaxAge = 10 * time.Minute

// DecisionConsumption is the durable record that one decision was consumed,
// together with the route the decision names. The route fields are the
// authoritative selection: the gateway must dispatch to the deployment the
// controller consumed, not to a newer catalogue mapping of the alias.
type DecisionConsumption struct {
	DecisionID          string
	SessionID           string
	ConsumedAt          time.Time
	ExpiresAt           time.Time
	AdmissionAttemptID  string
	SelectedAlias      string
	SelectedProvider   string
	SelectedDeployment string
}

// ConsumeRoutingDecision consumes one decision for one request and reports
// the route the decision names.
//
// The whole check runs in one write transaction, so two callers that present
// the same decision at the same time are ordered by the database: the first
// writes the consumption row, the second finds the primary key taken and
// fails with ErrDecisionConsumed. The write lock is taken when the
// transaction begins, so the ordering holds across processes and replicas
// that share the database.
//
// The decision must exist, belong to the session and be fresh. A missing
// decision and a decision of another session are both ErrDecisionNotFound;
// a stale decision is ErrDecisionStale. The consumption is refused before the
// row is written, so a refused request never burns the decision of another
// dispatch.
func (s *Store) ConsumeRoutingDecision(ctx context.Context, decisionID, sessionID string, maxAge time.Duration) (DecisionConsumption, error) {
	if decisionID == "" || sessionID == "" {
		return DecisionConsumption{}, ErrDecisionNotFound
	}
	if maxAge <= 0 {
		maxAge = DefaultDecisionMaxAge
	}
	now := time.Now().UTC()
	var out DecisionConsumption
	err := s.tx(ctx, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		row, err := q.GetRoutingDecisionForSession(ctx, sqlc.GetRoutingDecisionForSessionParams{
			DecisionID: decisionID,
			SessionID:  sessionID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDecisionNotFound
		}
		if err != nil {
			return classify(err)
		}
		createdAt, err := parseTS(row.CreatedAt)
		if err != nil {
			return fmt.Errorf("routing decision: %w", err)
		}
		// A decision stamped in the future is refused as well as an expired
		// one. The age of a decision is never negative, so a future stamp
		// would pass the check below and let a decision nobody can prove to
		// be fresh authorize a dispatch. The clocks of the two hosts have to
		// agree: a decision that cannot be trusted is not consumed.
		if createdAt.After(now) || now.Sub(createdAt) > maxAge {
			return ErrDecisionStale
		}
		if derefString(row.SelectedDeployment) == "" && derefString(row.SelectedAlias) != "" {
			// The decision names an alias but no deployment. The gateway
			// cannot enforce it, and the read of the decision refuses it as
			// well: consuming it would take the decision of another
			// dispatch away without serving this one.
			return ErrDecisionNoDeployment
		}
		expiresAt := createdAt.Add(maxAge)
		written, err := q.InsertRoutingDecisionConsumption(ctx, sqlc.InsertRoutingDecisionConsumptionParams{
			DecisionID: decisionID,
			SessionID:  sessionID,
			ConsumedAt: ts(now),
			ExpiresAt:  ts(expiresAt),
		})
		if err != nil {
			return classify(err)
		}
		if written == 0 {
			// The primary key of the consumption table is taken: another caller
			// consumed this decision first. The write changed nothing.
			return ErrDecisionConsumed
		}
		out = DecisionConsumption{
			DecisionID:         decisionID,
			SessionID:          sessionID,
			ConsumedAt:         now,
			ExpiresAt:          expiresAt,
			SelectedAlias:      derefString(row.SelectedAlias),
			SelectedProvider:   derefString(row.SelectedProvider),
			SelectedDeployment: derefString(row.SelectedDeployment),
		}
		return nil
	})
	if err != nil {
		return DecisionConsumption{}, err
	}
	return out, nil
}

// RoutingDecisionConsumption reads the consumption record of one decision.
// An absent record reads as absent, not as an error.
func (s *Store) RoutingDecisionConsumption(ctx context.Context, decisionID string) (DecisionConsumption, bool, error) {
	row, err := s.q.GetRoutingDecisionConsumption(ctx, decisionID)
	if errors.Is(err, sql.ErrNoRows) {
		return DecisionConsumption{}, false, nil
	}
	if err != nil {
		return DecisionConsumption{}, false, classify(err)
	}
	consumedAt, err := parseTS(row.ConsumedAt)
	if err != nil {
		return DecisionConsumption{}, false, fmt.Errorf("routing decision consumption: %w", err)
	}
	expiresAt, err := parseTS(row.ExpiresAt)
	if err != nil {
		return DecisionConsumption{}, false, fmt.Errorf("routing decision consumption: %w", err)
	}
	return DecisionConsumption{
		DecisionID: row.DecisionID,
		SessionID:  row.SessionID,
		ConsumedAt: consumedAt,
		ExpiresAt:  expiresAt,
	}, true, nil
}

// ClaimRoutingDecisionAdmission atomically claims the single admission for a
// consumed decision. It succeeds only when no attempt has claimed it before.
func (s *Store) ClaimRoutingDecisionAdmission(ctx context.Context, decisionID, attemptID string) (bool, error) {
	if decisionID == "" || attemptID == "" {
		return false, ErrDecisionNotFound
	}
	var claimed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE routing_decision_consumptions SET admission_attempt_id = ? WHERE decision_id = ? AND admission_attempt_id IS NULL`,
			attemptID, decisionID)
		if err != nil {
			return classify(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return classify(err)
		}
		claimed = n > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// RoutingDecisionConsumptionCount reports how many decisions are consumed.
// It exists for the tests that prove a single winner.
func (s *Store) RoutingDecisionConsumptionCount(ctx context.Context) (int64, error) {
	n, err := s.q.CountRoutingDecisionConsumptions(ctx)
	if err != nil {
		return 0, classify(err)
	}
	return n, nil
}
