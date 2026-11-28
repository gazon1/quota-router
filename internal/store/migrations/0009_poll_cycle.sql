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

-- Legacy rows are left unanchored: a database created before cycle ids existed
-- stored its snapshot, its health observation and its poll state in three
-- separate writes, so nothing in it proves that the three newest rows belong to
-- the same polling attempt. Pinning them to one cycle id would manufacture a
-- cycle that never happened — a snapshot from 12:00 paired with a health check
-- from 12:01 — and the reader would present it as current. So the rows stay
-- where they are, with a NULL cycle id, and the reader skips them: history is
-- preserved for diagnostics, but only a fresh committed cycle is actionable.
-- The first cycle after the upgrade gets the id 1, because the unanchored rows
-- do not occupy it.

-- +goose Down
ALTER TABLE quota_snapshots DROP COLUMN poll_cycle_id;
ALTER TABLE provider_health DROP COLUMN poll_cycle_id;
ALTER TABLE poll_state DROP COLUMN poll_cycle_id;
