-- Business ops reports (issue #29, web-shell#208): the business-ops
-- generator (workspace reports/business-ops/generate.py) publishes
-- host-local reports into ops_reports for the web-shell viewer. Extend
-- the kind CHECK beyond the cluster-ops cadence; (kind, period) UNIQUE
-- still makes regeneration idempotent per cadence.
ALTER TABLE ops_reports DROP CONSTRAINT ops_reports_kind_check;
ALTER TABLE ops_reports ADD CONSTRAINT ops_reports_kind_check
    CHECK (kind IN ('daily', 'weekly', 'monthly',
                    'business-daily', 'business-weekly', 'business-monthly'));
