-- name: ListLatestRoutingDecisions :many
SELECT id, decision_id, policy_version, session_id, selected_alias, selected_provider, selected_deployment,
       task_class, explicit, requested_alias, requested_provider, selected_reason_code, selected_reason,
       affinity_expires_at, payload, created_at
FROM routing_decisions
ORDER BY id DESC
LIMIT ?;

-- name: GetRoutingDecisionForSession :one
SELECT id, decision_id, policy_version, session_id, selected_alias, selected_provider, selected_deployment,
       task_class, explicit, requested_alias, requested_provider, selected_reason_code, selected_reason,
       affinity_expires_at, payload, created_at
FROM routing_decisions
WHERE decision_id = ? AND session_id = ?
ORDER BY id DESC
LIMIT 1;

-- name: InsertRoutingDecision :one
INSERT INTO routing_decisions
  (decision_id, policy_version, session_id, selected_alias, selected_provider, selected_deployment,
   task_class, explicit, requested_alias, requested_provider, selected_reason_code, selected_reason,
   affinity_expires_at, payload, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: InsertRoutingDecisionCandidate :exec
INSERT INTO routing_decision_candidates
  (decision_row_id, decision_id, ordinal, alias, provider, selected, eligible, eliminated_stage,
   reason_code, reason, transient, quota_state, quota_unknown_reason, quota_observed_at, quota_reset_at,
   health_state, health_reason, health_observed_at, cooldown_until, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListDecisionCandidates :many
SELECT id, decision_row_id, decision_id, ordinal, alias, provider, selected, eligible, eliminated_stage, reason_code,
       reason, transient, quota_state, quota_unknown_reason, quota_observed_at, quota_reset_at,
       health_state, health_reason, health_observed_at, cooldown_until, created_at
FROM routing_decision_candidates
WHERE decision_id IN (sqlc.slice('decision_ids'))
ORDER BY decision_id, ordinal;

-- name: InsertRoutingDecisionConsumption :execrows
-- The consumption is written once and never updated: the primary key of the
-- table is the decision id, so a second consumption of the same decision
-- writes no row and the caller learns that it lost the race.
INSERT INTO routing_decision_consumptions (decision_id, session_id, consumed_at, expires_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (decision_id) DO NOTHING
;

-- name: GetRoutingDecisionConsumption :one
SELECT decision_id, session_id, consumed_at, expires_at
FROM routing_decision_consumptions
WHERE decision_id = ?;

-- name: CountRoutingDecisionConsumptions :one
SELECT COUNT(*) FROM routing_decision_consumptions;
