-- name: GetUsageRecordByIdentity :one
SELECT request_id, attempt, event_id, schema_version, provider, model, task_class, route_source,
       input_tokens, input_provenance, output_tokens, output_provenance, source, outcome, error_class,
       stream_state, ttft_ms, latency_ms, decision_id, admission_attempt_id, observed_at, observed_at_reported, received_at
FROM usage_records
WHERE request_id = ? AND attempt = ?;
