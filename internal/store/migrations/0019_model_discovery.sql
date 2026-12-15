-- The last-known-good model discovery of every provider (issue #226).
--
-- Two tables on purpose: the state of the refresh (when it ran, whether it
-- worked) and the models it found. A provider that stops answering must not
-- erase the models of its last good refresh, so the entries survive a failed
-- refresh and the state says the result is stale.
--
-- The entries are observations, never configuration: a discovered model is
-- not routable until an operator puts it in the catalogue. Only the provider
-- id and the model id are stored, so no credential and no prompt reaches
-- this table.

-- +goose Up
CREATE TABLE model_discovery_state (
    provider        TEXT PRIMARY KEY,
    -- NULL until a refresh establishes a listing; a later failure leaves it
    -- alone, so the last good refresh stays visible.
    last_success_at TEXT,
    last_attempt_at TEXT NOT NULL,
    state           TEXT NOT NULL DEFAULT 'unknown',
    error           TEXT NOT NULL DEFAULT ''
);

CREATE TABLE model_discovery_entry (
    provider      TEXT NOT NULL,
    model_id      TEXT NOT NULL,
    first_seen_at TEXT NOT NULL,
    last_seen_at  TEXT NOT NULL,
    PRIMARY KEY (provider, model_id)
);

-- +goose Down
DROP TABLE model_discovery_entry;
DROP TABLE model_discovery_state;
