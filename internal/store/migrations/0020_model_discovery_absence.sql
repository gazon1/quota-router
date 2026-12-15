-- The grace of a disappeared model of the observed catalogue (#232).
--
-- A model the provider no longer lists is marked absent instead of being
-- removed at once: the record keeps its history, and the grace policy
-- decides when it leaves the observed catalogue. The absence is a fact of
-- the observation, not of the operator's policy: the operator's entry stays
-- where it is, and one listing that lost a model does not delete it.
--
-- The column is NULL for a model the provider still lists.

-- +goose Up
ALTER TABLE model_discovery_entry ADD COLUMN absent_since TEXT;

-- +goose Down
ALTER TABLE model_discovery_entry DROP COLUMN absent_since;
