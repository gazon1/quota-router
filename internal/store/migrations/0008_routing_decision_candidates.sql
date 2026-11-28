-- Routing decision candidates: the evaluated candidate set of every decision.
--
-- routing_decision_candidates holds the candidates the selector looked at, in
-- evaluation order, with the stable reason code that decided each fate and the
-- quota/health values the hard checks read. The rows cascade with their
-- decision, so pruning history never leaves orphan candidates behind and a
-- decision never keeps candidates without its row.
--
-- The decision row gains the structured fields the history is queried by. They
-- are nullable: a decision made before this migration has none. The task class
-- is not added here — migration 0007 already put it on the decision row.
--
-- The outcome detail this history correlates lives in usage_records, whose
-- contract migration 0007 owns: latency, error class and the outcome
-- vocabulary are read from there, never duplicated here.

-- +goose Up
CREATE TABLE routing_decision_candidates (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    -- The decision row this candidate belongs to. Cascading is what keeps the
    -- candidate set and its decision from ever disagreeing.
    decision_row_id      INTEGER NOT NULL REFERENCES routing_decisions (id) ON DELETE CASCADE,
    -- The stable decision id, copied for the correlation queries that do not
    -- want to join.
    decision_id          TEXT NOT NULL,
    -- Evaluation order, 1-based. One candidate per position.
    ordinal              INTEGER NOT NULL CHECK (ordinal > 0),
    alias                TEXT NOT NULL,
    provider             TEXT NOT NULL,
    selected             INTEGER NOT NULL CHECK (selected IN (0, 1)),
    -- Whether the candidate satisfied every hard constraint.
    eligible             INTEGER NOT NULL CHECK (eligible IN (0, 1)),
    -- The stage that eliminated the candidate; NULL when it was not eliminated.
    eliminated_stage     TEXT,
    -- The stable reason code; the prose beside it may be reworded.
    reason_code          TEXT NOT NULL CHECK (reason_code <> ''),
    reason               TEXT,
    transient            INTEGER NOT NULL DEFAULT 0 CHECK (transient IN (0, 1)),
    -- The quota values the decision acted on. NULL means the provider carried
    -- no observation, not zero and not available.
    quota_state          TEXT,
    quota_unknown_reason TEXT,
    quota_observed_at    TEXT,
    quota_reset_at       TEXT,
    -- The health values the decision acted on, with the same NULL meaning.
    health_state         TEXT,
    health_reason        TEXT,
    health_observed_at   TEXT,
    cooldown_until       TEXT,
    created_at           TEXT NOT NULL,
    UNIQUE (decision_row_id, alias),
    UNIQUE (decision_row_id, ordinal)
);

CREATE INDEX routing_decision_candidates_decision_id ON routing_decision_candidates (decision_id, ordinal);

-- The decision row gains the structured fields the decision history is queried
-- by. They are nullable: a decision made before this migration has none.
ALTER TABLE routing_decisions ADD COLUMN requested_alias TEXT;
ALTER TABLE routing_decisions ADD COLUMN requested_provider TEXT;
ALTER TABLE routing_decisions ADD COLUMN selected_reason_code TEXT;
ALTER TABLE routing_decisions ADD COLUMN selected_reason TEXT;
ALTER TABLE routing_decisions ADD COLUMN affinity_expires_at TEXT;

CREATE INDEX routing_decisions_created_at ON routing_decisions (created_at);
CREATE INDEX routing_decisions_selected_provider_created_at ON routing_decisions (selected_provider, created_at);

-- +goose Down
DROP INDEX routing_decisions_selected_provider_created_at;
DROP INDEX routing_decisions_created_at;
ALTER TABLE routing_decisions DROP COLUMN affinity_expires_at;
ALTER TABLE routing_decisions DROP COLUMN selected_reason;
ALTER TABLE routing_decisions DROP COLUMN selected_reason_code;
ALTER TABLE routing_decisions DROP COLUMN requested_provider;
ALTER TABLE routing_decisions DROP COLUMN requested_alias;

DROP TABLE routing_decision_candidates;
