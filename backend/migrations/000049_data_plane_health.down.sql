ALTER TABLE data_planes
    DROP COLUMN IF EXISTS upstream_health,
    DROP COLUMN IF EXISTS health_reported_at;
