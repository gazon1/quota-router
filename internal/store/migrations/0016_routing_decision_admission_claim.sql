-- +goose Up
ALTER TABLE routing_decision_consumptions ADD COLUMN admission_attempt_id TEXT;

-- +goose Down
ALTER TABLE routing_decision_consumptions DROP COLUMN admission_attempt_id;
