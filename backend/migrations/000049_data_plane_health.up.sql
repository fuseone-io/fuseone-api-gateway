-- The health of the upstream nodes each data plane checks: its last report
-- (it sends one when a node's health changes, and every 30 s), as JSON.
ALTER TABLE data_planes
    ADD COLUMN IF NOT EXISTS upstream_health JSONB NOT NULL DEFAULT '[]',
    ADD COLUMN IF NOT EXISTS health_reported_at TIMESTAMPTZ;
