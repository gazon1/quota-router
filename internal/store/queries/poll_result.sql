-- name: NextPollCycleID :one
SELECT MAX(c) + 1 FROM (
    SELECT COALESCE(MAX(s.poll_cycle_id), 0) AS c FROM quota_snapshots s WHERE s.provider = sqlc.arg(provider)
    UNION ALL
    SELECT COALESCE(MAX(h.poll_cycle_id), 0) AS c FROM provider_health h WHERE h.provider = sqlc.arg(provider)
    UNION ALL
    SELECT COALESCE(MAX(p.poll_cycle_id), 0) AS c FROM poll_state p WHERE p.provider = sqlc.arg(provider)
);

-- name: InsertQuotaSnapshot :one
INSERT INTO quota_snapshots (provider, poll_cycle_id, state, unknown_reason, source, confidence, observed_at, error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: InsertQuotaWindow :exec
INSERT INTO quota_windows (snapshot_id, window, unit, limit_value, used_value, remaining_value, reset_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: InsertProviderHealth :exec
INSERT INTO provider_health (provider, poll_cycle_id, state, observed_at, error, cooldown_until)
VALUES (?, ?, ?, ?, ?, ?);
