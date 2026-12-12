-- Durable runs on the Kubernetes agent: per-run journal, claim epoch and
-- takeover state. See docs/superpowers/specs/2026-12-11-k8s-durable-runs-design.md.
ALTER TABLE runs
    ADD COLUMN durable boolean NOT NULL DEFAULT false,
    ADD COLUMN claim_epoch integer NOT NULL DEFAULT 0,
    ADD COLUMN takeover_after timestamptz NULL,
    ADD COLUMN takeover_group text NULL,
    ADD COLUMN call_parent_run_id uuid NULL,
    ADD COLUMN call_idempotency_key text NULL;

CREATE UNIQUE INDEX runs_call_idempotency
    ON runs (call_parent_run_id, call_idempotency_key)
    WHERE call_idempotency_key IS NOT NULL;

CREATE INDEX runs_awaiting_takeover
    ON runs (takeover_group, takeover_after)
    WHERE takeover_after IS NOT NULL;

ALTER TABLE agents ADD COLUMN takeover_group text NULL;

CREATE TABLE run_journal (
    run_id     uuid        NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq        bigint      NOT NULL,
    key        text        NOT NULL,
    kind       text        NOT NULL,
    payload    jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, seq),
    UNIQUE (run_id, key)
);

CREATE TABLE run_log_offsets (
    run_id     uuid   NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    stream_key text   NOT NULL,
    end_offset bigint NOT NULL,
    PRIMARY KEY (run_id, stream_key)
);
