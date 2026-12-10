-- name: UpsertPerformanceSession :exec
INSERT INTO performance_sessions (session_id, route, switched_at, cooldown_until, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (session_id) DO UPDATE SET
  route = excluded.route,
  switched_at = excluded.switched_at,
  cooldown_until = excluded.cooldown_until,
  updated_at = excluded.updated_at;
