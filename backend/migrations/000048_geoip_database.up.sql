BEGIN;

-- How the control plane keeps the GeoIP database it streams to data
-- planes: one row. The license key is sealed with GATEWAY_CONFIG_KEY.
CREATE TABLE IF NOT EXISTS geoip_settings (
    id             BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    enabled        BOOLEAN NOT NULL DEFAULT FALSE,
    edition        TEXT NOT NULL DEFAULT 'GeoLite2-City',
    account_id     TEXT NOT NULL DEFAULT '',
    license_key    TEXT NOT NULL DEFAULT '',
    refresh_hours  INTEGER NOT NULL DEFAULT 24 CHECK (refresh_hours BETWEEN 1 AND 720),
    last_check_at  TIMESTAMPTZ,
    last_error     TEXT NOT NULL DEFAULT '',
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
INSERT INTO geoip_settings (id) VALUES (TRUE) ON CONFLICT DO NOTHING;

-- The database in use: one row, replaced by each newer download.
CREATE TABLE IF NOT EXISTS geoip_database (
    id          BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    edition     TEXT NOT NULL,
    version     TEXT NOT NULL,
    sha256      TEXT NOT NULL,
    size        BIGINT NOT NULL,
    fetched_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    data        BYTEA NOT NULL
);

-- What each data plane reports it uses.
ALTER TABLE data_planes
    ADD COLUMN IF NOT EXISTS geoip_type TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS geoip_build_epoch BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS geoip_sha256 TEXT NOT NULL DEFAULT '';

COMMIT;
