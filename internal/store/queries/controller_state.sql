-- name: GetControllerState :one
SELECT value FROM controller_state WHERE key = ?;

-- name: UpsertControllerState :exec
INSERT INTO controller_state (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at;
