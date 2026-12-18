package server

import "time"

// DecisionDoc is the narrow handoff document the gateway reads for one
// decision. It mirrors the contract of the embedded gateway hook: the
// gateway verifies the identity, the version and the freshness of the
// document itself and refuses everything it cannot trust.
type DecisionDoc struct {
	// DocumentVersion is the schema version of this document. It is separate
	// from Version, which is the monotonic state version of the decision: a
	// consumer that does not understand DocumentVersion must refuse the
	// document instead of interpreting fields whose meaning may have changed.
	DocumentVersion  int       `json:"document_version"`
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	SelectedReason   string    `json:"selected_reason_code,omitempty"`
	NoRouteReason    string    `json:"no_route_reason_code,omitempty"`
}

// DecisionDocumentVersion is the schema version of the decision document the
// controller serves. It changes only when the meaning of a field changes.
const DecisionDocumentVersion = 1
