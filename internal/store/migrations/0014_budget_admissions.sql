-- The admission ledger of the local daily request budgets (issue #172).
--
-- One row is one admitted attempt. The ledger is the authority for a cap:
-- usage_records is observational telemetry, its callback is best-effort, and a
-- missing usage row never means zero requests. A row therefore exists only
-- for an attempt that was admitted, and it is never removed when the attempt
-- later fails, is cancelled or has an unknown outcome: an ambiguous attempt
-- stays charged.
--
-- The identity is canonical: provider is the provider id and model is the
-- upstream model id, both from the catalogue. A client alias, a LiteLLM
-- model name and a deployment id are projections and are not stored, so two
-- aliases that reach the same upstream model charge one counter.
--
-- attempt_id is the opaque identity of the attempt and is unique: one attempt
-- never consumes two slots, and a retry carries a new identity.
--
-- Only the identity and the instant are stored. No prompt, response, tool
-- payload, credential or provider error reaches this table.

-- +goose Up
CREATE TABLE budget_admissions (
    attempt_id  TEXT PRIMARY KEY,
    provider    TEXT NOT NULL,
    model       TEXT NOT NULL,
    admitted_at TEXT NOT NULL
);

-- The provider-wide count and the provider-and-model count are the two reads
-- the admission needs, and both are bounded by the current period.
CREATE INDEX budget_admissions_provider_admitted_at ON budget_admissions (provider, admitted_at);
CREATE INDEX budget_admissions_provider_model_admitted_at ON budget_admissions (provider, model, admitted_at);

-- +goose Down
DROP TABLE budget_admissions;
