-- Polling cycle identity: the snapshot, the health observation and the poll
-- state anchor of one cycle carry the same cycle id, so a reader can never pair
-- a snapshot with a health observation or a freshness anchor from different
-- polling cycles. The cycle id is assigned by SavePollResult when a cycle is
-- committed, and every statement of that cycle writes the same value.
--
-- +goose Up
ALTER TABLE quota_snapshots ADD COLUMN poll_cycle_id INTEGER;
ALTER TABLE provider_health ADD COLUMN poll_cycle_id INTEGER;
ALTER TABLE poll_state ADD COLUMN poll_cycle_id INTEGER;

-- Backfill for databases created before cycle ids existed: their rows belong to
-- one legacy cycle per provider and carry NULL. Pinning each provider's newest
-- row to the initial cycle id keeps the cycle readers selecting the pre-existing
-- observation instead of comparing NULL against a MAX that is NULL too, and it
-- puts the next committed cycle after the legacy one. Older rows stay unanchored:
-- only the newest per provider is paired with a freshness anchor, so history is
-- never misread as the current cycle.
UPDATE quota_snapshots SET poll_cycle_id = 1
 WHERE poll_cycle_id IS NULL
   AND id IN (SELECT MAX(id) FROM quota_snapshots GROUP BY provider);
UPDATE provider_health SET poll_cycle_id = 1
 WHERE poll_cycle_id IS NULL
   AND id IN (SELECT MAX(id) FROM provider_health GROUP BY provider);
UPDATE poll_state SET poll_cycle_id = 1 WHERE poll_cycle_id IS NULL;

-- +goose Down
ALTER TABLE quota_snapshots DROP COLUMN poll_cycle_id;
ALTER TABLE provider_health DROP COLUMN poll_cycle_id;
ALTER TABLE poll_state DROP COLUMN poll_cycle_id;
