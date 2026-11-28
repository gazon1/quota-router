-- Performance state for the routing hysteresis of issue #25.
--
-- One row per session: the route performance currently prefers, when the last
-- performance-driven switch happened, and until when the session may not
-- switch again.
--
-- This is the minimal state the switching rule needs; it holds no telemetry
-- and no summary. The summary itself is derived from the canonical events on
-- every decision, so a stale row can never make the selector read an old
-- measurement.

-- +goose Up
CREATE TABLE performance_sessions (
    session_id      TEXT PRIMARY KEY,
    -- The alias performance currently prefers. Empty when the preference has
    -- not displaced the configured order yet.
    route           TEXT NOT NULL DEFAULT '',
    -- When the last performance-driven switch happened.
    switched_at     TEXT,
    -- Until when the session may not switch again because of that switch.
    cooldown_until  TEXT,
    updated_at      TEXT NOT NULL
);

CREATE INDEX performance_sessions_updated_at ON performance_sessions (updated_at);

-- +goose Down
DROP TABLE performance_sessions;
