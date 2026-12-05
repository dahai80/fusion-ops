-- Ops reports (issue #24): published daily/weekly/monthly operational
-- reports consumed by the web-shell report viewer (web-shell#206) through
-- the :11400 read API. Idempotent per (kind, period) — regenerating a
-- period replaces the body.
CREATE TABLE IF NOT EXISTS ops_reports (
    id         BIGSERIAL PRIMARY KEY,
    kind       TEXT        NOT NULL CHECK (kind IN ('daily', 'weekly', 'monthly')),
    period     TEXT        NOT NULL,
    title      TEXT        NOT NULL,
    body_md    TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (kind, period)
);

CREATE INDEX IF NOT EXISTS idx_ops_reports_kind_created ON ops_reports (kind, created_at DESC);
