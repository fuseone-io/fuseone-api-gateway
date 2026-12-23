-- The log engine of each environment: where the console reads its access
-- logs. 'logstore' is fuseone-gw's own engine (Parquet in a bucket, read
-- through `fuseone-gw logs serve`); the token is encrypted.
CREATE TABLE IF NOT EXISTS environment_log_engines (
    environment_id    UUID PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    engine            TEXT NOT NULL DEFAULT 'none' CHECK (engine IN ('none', 'logstore')),
    url               TEXT NOT NULL DEFAULT '',
    token             BYTEA,
    store_environment TEXT NOT NULL DEFAULT '',
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

UPDATE roles
SET permissions = permissions || '["logs:read"]'::jsonb
WHERE name IN ('editor', 'viewer') AND NOT permissions ? 'logs:read';
