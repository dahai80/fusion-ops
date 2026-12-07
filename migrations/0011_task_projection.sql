-- Task-efficiency projection (issue #30, plan architecture/task-efficiency-1207.md
-- §3.6/§4): metadata-only projection of work items and model-call usage
-- facts into fusion_ops. No prompts, scripts, attachments, or user emails
-- are persisted. Idempotent upsert keyed by (tenant, source, event_id);
-- duplicate logical calls (same call reported by two planes) dedupe on the
-- call key. Unknown usage stays NULL — never coerced to 0.
CREATE TABLE IF NOT EXISTS task_items (
    id                      BIGSERIAL PRIMARY KEY,
    tenant_id               TEXT NOT NULL,
    product                 TEXT NOT NULL,
    work_item_id            TEXT NOT NULL,
    task_type               TEXT NOT NULL DEFAULT '',
    business_ref            TEXT NOT NULL DEFAULT '',
    acceptance_rule_version TEXT NOT NULL DEFAULT '',
    outcome                 TEXT NOT NULL DEFAULT 'pending'
                            CHECK (outcome IN ('accepted', 'rejected', 'cancelled', 'pending')),
    outcome_version         TEXT NOT NULL DEFAULT '',
    accepted_at             TIMESTAMPTZ,
    first_seen_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    schema_version          INT NOT NULL DEFAULT 1,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, product, work_item_id)
);

CREATE TABLE IF NOT EXISTS task_call_events (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         TEXT NOT NULL,
    source            TEXT NOT NULL,
    event_id          TEXT NOT NULL,
    product           TEXT NOT NULL DEFAULT '',
    work_item_id      TEXT NOT NULL,
    attempt_id        TEXT NOT NULL DEFAULT '',
    logical_call_id   TEXT NOT NULL DEFAULT '',
    trace_id          TEXT NOT NULL DEFAULT '',
    arm               TEXT NOT NULL DEFAULT '',
    model             TEXT NOT NULL DEFAULT '',
    input_tokens      BIGINT,
    output_tokens     BIGINT,
    cache_read_tokens BIGINT,
    cache_write_tokens BIGINT,
    usage_quality     TEXT NOT NULL DEFAULT 'unknown'
                      CHECK (usage_quality IN ('reported', 'estimated', 'unknown', 'confirmed_zero')),
    status            TEXT NOT NULL DEFAULT '',
    event_time        TIMESTAMPTZ NOT NULL,
    schema_version    INT NOT NULL DEFAULT 1,
    UNIQUE (tenant_id, source, event_id)
);

-- Same logical call reported twice (request plane + gateway plane) lands once.
CREATE UNIQUE INDEX IF NOT EXISTS idx_task_calls_logical
    ON task_call_events (tenant_id, logical_call_id) WHERE logical_call_id <> '';

CREATE INDEX IF NOT EXISTS idx_task_calls_item_time
    ON task_call_events (tenant_id, work_item_id, event_time);
CREATE INDEX IF NOT EXISTS idx_task_items_tenant_outcome
    ON task_items (tenant_id, outcome);

-- Watermarks for watermarked incremental exports (read-only from services;
-- PG databases never write into each other).
CREATE TABLE IF NOT EXISTS task_export_watermarks (
    tenant_id       TEXT NOT NULL,
    source          TEXT NOT NULL,
    last_event_id   TEXT NOT NULL DEFAULT '',
    last_event_time TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, source)
);
