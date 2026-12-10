-- name: UpsertSessionAffinity :exec
INSERT INTO session_affinity (session_id, alias, created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (session_id) DO UPDATE SET
  alias = excluded.alias,
  updated_at = excluded.updated_at,
  expires_at = excluded.expires_at;
