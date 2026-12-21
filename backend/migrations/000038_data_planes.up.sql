-- fuseone-gw data planes known to the control plane: one row per client
-- certificate issued. A data plane is identified by its certificate's serial;
-- revoking it refuses its certificate from then on.
CREATE TABLE IF NOT EXISTS data_planes (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    environment_id  UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    cert_serial     TEXT NOT NULL UNIQUE,
    cert_expires_at TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ,
    last_seen_at    TIMESTAMPTZ,
    last_revision   BIGINT NOT NULL DEFAULT 0,
    last_addr       TEXT NOT NULL DEFAULT '',
    version         TEXT NOT NULL DEFAULT '',
    hostname        TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS data_planes_active_name
    ON data_planes (environment_id, name) WHERE revoked_at IS NULL;
