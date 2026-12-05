-- fusion-site#215: structured in-site feedback (floating widget + footer
-- link). Rows are written by fusion-gateway /api/feedback on behalf of the
-- site BFF; class carries the widget type (bug | feature | experience).
-- payload holds the widget fields (description / path / contact / source);
-- rows written before this migration keep payload = '{}'.
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS payload JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT now();
