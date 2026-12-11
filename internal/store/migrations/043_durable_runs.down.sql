DROP TABLE IF EXISTS run_log_offsets;
DROP TABLE IF EXISTS run_journal;
ALTER TABLE agents DROP COLUMN IF EXISTS takeover_group;
DROP INDEX IF EXISTS runs_awaiting_takeover;
DROP INDEX IF EXISTS runs_call_idempotency;
ALTER TABLE runs
    DROP COLUMN IF EXISTS call_idempotency_key,
    DROP COLUMN IF EXISTS call_parent_run_id,
    DROP COLUMN IF EXISTS takeover_group,
    DROP COLUMN IF EXISTS takeover_after,
    DROP COLUMN IF EXISTS claim_epoch,
    DROP COLUMN IF EXISTS durable;
