-- Each running control plane process (an instance) and each Watch stream
-- it serves: the console tells, per environment, what each data plane was
-- sent and what it confirmed applying, across control plane replicas.
-- data_planes keeps its current stream, as before.
--
-- seen_at is rewritten on every row every 30 s: no index covers it, so
-- those updates can stay HOT (fillfactor 70 leaves them room).
CREATE TABLE IF NOT EXISTS control_plane_instances (
    instance_id  UUID PRIMARY KEY,
    hostname     TEXT NOT NULL DEFAULT '',
    version      TEXT NOT NULL DEFAULT '',
    capabilities TEXT[] NOT NULL DEFAULT '{}',
    started_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    seen_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    stopped_at   TIMESTAMPTZ
) WITH (fillfactor = 70);

CREATE TABLE IF NOT EXISTS data_plane_streams (
    stream_id        UUID PRIMARY KEY,
    data_plane_id    UUID NOT NULL REFERENCES data_planes(id) ON DELETE CASCADE,
    environment_id   UUID NOT NULL,
    instance_id      UUID NOT NULL REFERENCES control_plane_instances(instance_id) ON DELETE RESTRICT,
    peer_addr        TEXT NOT NULL DEFAULT '',
    version          TEXT NOT NULL DEFAULT '',
    capabilities     TEXT[] NOT NULL DEFAULT '{}',
    -- the configuration it gets: with bound consumers, or without
    form             TEXT NOT NULL CHECK (form IN ('enforcing', 'legacy')),
    opened_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    seen_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- since when it waits for a confirmation
    progress_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_revision    BIGINT,
    sent_at          TIMESTAMPTZ,
    applied_revision BIGINT,
    refused_revision BIGINT NOT NULL DEFAULT 0,
    reported_at      TIMESTAMPTZ,
    reported_with_id BOOLEAN NOT NULL DEFAULT false,
    closed_at        TIMESTAMPTZ,
    -- 000073 and 000076 add them to a table made before them; this keeps
    -- them when this migration arrives after those.
    confirmed_lease_revision BIGINT,
    cache_unsafe     BOOLEAN NOT NULL DEFAULT FALSE
) WITH (fillfactor = 70);

CREATE INDEX IF NOT EXISTS data_plane_streams_open_environment
    ON data_plane_streams (environment_id) WHERE closed_at IS NULL;
CREATE INDEX IF NOT EXISTS data_plane_streams_instance ON data_plane_streams (instance_id);
CREATE INDEX IF NOT EXISTS data_plane_streams_data_plane ON data_plane_streams (data_plane_id);
CREATE INDEX IF NOT EXISTS data_plane_streams_closed
    ON data_plane_streams (closed_at) WHERE closed_at IS NOT NULL;
