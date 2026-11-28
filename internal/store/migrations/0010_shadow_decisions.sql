-- Shadow evaluations (issue #28): what the routing policy would have selected.
--
-- A shadow record is counterfactual metadata. It is kept in its own table, not
-- in routing_decisions: the live decision is what was returned to the agent,
-- and mixing a hypothesis into that history would make the two
-- indistinguishable to every reader, including the report that compares them.
--
-- The payload holds the evaluation the policy produced — the suggestion, the
-- rejected candidates and the observations the checks read. It carries routing
-- metadata only: no prompt, no response, no tool argument, no secret.
--
-- decision_id links the evaluation to the live decision it belongs to. It is
-- nullable: an evaluation that could not be tied to a live decision is still
-- worth keeping, as long as it says it was unavailable.

-- +goose Up
CREATE TABLE shadow_decisions (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    -- Identifier of the evaluation. Distinct from the decision it correlates
    -- with, so a shadow record is never mistaken for a live one.
    shadow_id          TEXT NOT NULL UNIQUE,
    -- The live decision this evaluation belongs to. NULL when there was none.
    decision_id        TEXT,
    session_id         TEXT NOT NULL,
    policy_version     TEXT NOT NULL,
    -- Fingerprint of the catalogue and policy configuration the suggestion was
    -- made with.
    config_fingerprint TEXT NOT NULL,
    task_class         TEXT,
    requested_alias    TEXT,
    requested_provider TEXT,
    -- What the policy would have selected. NULL when no candidate was eligible.
    suggested_alias    TEXT,
    suggested_provider TEXT,
    -- The route the live decision actually returned.
    live_alias         TEXT,
    live_provider      TEXT,
    reason_code        TEXT,
    reason             TEXT,
    -- ok when the evaluation ran against a consistent snapshot, unavailable
    -- when it could not. An unavailable evaluation carries no suggestion.
    status             TEXT NOT NULL CHECK (status IN ('ok', 'unavailable')),
    status_reason      TEXT,
    -- The instant of the state snapshot the evaluation used — the same instant
    -- the live decision was made from.
    snapshot_at        TEXT,
    payload            TEXT NOT NULL,
    created_at         TEXT NOT NULL
);

CREATE INDEX shadow_decisions_created_at ON shadow_decisions (created_at);
CREATE INDEX shadow_decisions_decision_id ON shadow_decisions (decision_id);

-- +goose Down
DROP TABLE shadow_decisions;
