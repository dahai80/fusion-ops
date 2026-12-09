-- Issue #35: push heartbeat ingest appends health_probe events with
-- source='push'. Extend the source CHECK constraint accordingly (previous
-- states: 0001 v1 set, 0002 +ops, 0003 +broker).

ALTER TABLE ops_events DROP CONSTRAINT ops_events_source_check;
ALTER TABLE ops_events ADD CONSTRAINT ops_events_source_check
    CHECK (source IN ('gateway', 'identity', 'commerce', 'cowork', 'autotest', 'support', 'ops', 'broker', 'push'));
