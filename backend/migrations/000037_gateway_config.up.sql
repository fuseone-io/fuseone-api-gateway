-- Gateway configuration in Postgres, per environment: the source the control
-- plane streams to fuseone-gw data planes. Every change bumps the
-- environment's revision and is announced on the gateway_config channel.
CREATE TABLE IF NOT EXISTS gateway_config_revisions (
    environment_id UUID PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    revision       BIGINT NOT NULL DEFAULT 0,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS gateway_resources (
    environment_id UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    kind           TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    value          JSONB NOT NULL,
    revision       BIGINT NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (environment_id, kind, resource_id)
);
