
-- The durable record of one consumed routing decision. The decision id is
-- the primary key, so the database itself refuses a second consumption: the
-- single-winner guarantee does not depend on the memory of one gateway
-- process and survives a restart or another replica.
--
-- The row expires with the decision it protects. A decision that is stale
-- cannot be consumed at all, so the record of its consumption stops meaning
-- anything at the same moment.

-- +goose Up
CREATE TABLE routing_decision_consumptions (
    decision_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    consumed_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

-- +goose Down
DROP TABLE routing_decision_consumptions;
