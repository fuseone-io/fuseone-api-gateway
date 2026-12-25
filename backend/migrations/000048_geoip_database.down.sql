BEGIN;

ALTER TABLE data_planes
    DROP COLUMN IF EXISTS geoip_type,
    DROP COLUMN IF EXISTS geoip_build_epoch,
    DROP COLUMN IF EXISTS geoip_sha256;
DROP TABLE IF EXISTS geoip_database;
DROP TABLE IF EXISTS geoip_settings;

COMMIT;
