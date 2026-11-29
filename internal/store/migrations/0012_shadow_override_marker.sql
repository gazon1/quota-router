-- The shadow evaluation records whether the request named its own route.
--
-- The classification of an evaluation as policy evidence must not depend on
-- its payload being readable: a record whose payload cannot be read still has
-- to say that the request carried an explicit override, or a rejected override
-- would be counted as evidence about the policy. The marker is a column of
-- its own, so it survives a payload that cannot be decoded.
--
-- The column is a flag, not a claim: it says that the request carried an
-- override, not that the override was applied.

-- +goose Up
ALTER TABLE shadow_decisions ADD COLUMN override_requested INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE shadow_decisions DROP COLUMN override_requested;
