-- name: GetPollState :one
SELECT last_attempt_at, last_success_at FROM poll_state WHERE provider = ?;

-- name: ListPollStates :many
SELECT provider, last_attempt_at FROM poll_state;

-- name: UpsertPollState :exec
INSERT INTO poll_state (provider, poll_cycle_id, last_attempt_at, last_success_at) VALUES (?, ?, ?, ?)
ON CONFLICT (provider) DO UPDATE SET
   poll_cycle_id = excluded.poll_cycle_id,
   last_attempt_at = excluded.last_attempt_at,
   last_success_at = CASE
       WHEN excluded.last_success_at IS NULL THEN poll_state.last_success_at
       WHEN poll_state.last_success_at IS NULL OR excluded.last_success_at > poll_state.last_success_at
           THEN excluded.last_success_at
       ELSE poll_state.last_success_at
   END;
