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

-- The records that were written before this column existed carry the answer in
-- their payload: a decision that names an override says so in its
-- `override_requested` flag and in the request it evaluated. The column is
-- backfilled from those readable payloads, so a legacy record that carried an
-- override is not counted as policy evidence after the upgrade.
--
-- A payload that cannot be read is left alone: the marker says nothing about
-- it, and the record is excluded from the evidence as unreadable anyway. An
-- unreadable legacy payload is therefore not classified retrospectively.
UPDATE shadow_decisions
SET override_requested = 1
WHERE override_requested = 0
  AND json_valid(payload)
  AND (json_extract(payload, '$.override_requested') = 1
       OR json_extract(payload, '$.request.override') IS NOT NULL);

-- +goose Down
ALTER TABLE shadow_decisions DROP COLUMN override_requested;
