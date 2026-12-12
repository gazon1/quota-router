-- +goose Up
ALTER TABLE usage_records ADD COLUMN admission_attempt_id TEXT;

-- +goose Down
ALTER TABLE usage_records DROP COLUMN admission_attempt_id;
