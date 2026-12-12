-- +goose Up
CREATE UNIQUE INDEX usage_records_admission_attempt_id_unique
    ON usage_records (admission_attempt_id)
    WHERE admission_attempt_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS usage_records_admission_attempt_id_unique;
