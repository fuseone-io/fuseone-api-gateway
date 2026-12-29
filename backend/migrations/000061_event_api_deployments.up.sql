-- An Event API is deployed per environment, as an API is: its routes, what
-- they were built from and who deployed it, in each environment. The
-- event_apis columns route_ids, deployed_at and deployed_by are no longer
-- written; the next release drops them.
CREATE TABLE event_api_deployments (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- An Event API is deleted once its routes are removed everywhere.
    event_api_id         UUID NOT NULL REFERENCES event_apis(id) ON DELETE RESTRICT,
    environment_id       UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    route_ids            JSONB NOT NULL DEFAULT '[]',
    -- the Event API's settings the routes were built from (slug,
    -- context_path, plugins and the protocols with a route)
    snapshot             JSONB NOT NULL,
    deployed_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deployed_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    -- the promotion this deployment is of; NULL for a deploy
    promotion_request_id UUID REFERENCES promotion_requests(id) ON DELETE SET NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (event_api_id, environment_id)
);
CREATE INDEX event_api_deployments_environment ON event_api_deployments (environment_id);

-- The Event Gateway serves the active Event APIs: those deployed in at
-- least one environment. The status follows the deployments, whatever
-- removes them (an environment's deletion included).
CREATE OR REPLACE FUNCTION sync_event_api_status() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    api UUID := COALESCE(NEW.event_api_id, OLD.event_api_id);
    next TEXT;
BEGIN
    -- Direct deployments take this lock in the deployer. Environment
    -- deletion reaches us through a cascade. Serialize both paths before
    -- counting the remaining deployments in a fresh READ COMMITTED snapshot.
    PERFORM 1 FROM event_apis WHERE id = api FOR NO KEY UPDATE;
    next := CASE WHEN EXISTS (SELECT 1 FROM event_api_deployments WHERE event_api_id = api)
        THEN 'active' ELSE 'draft' END;
    UPDATE event_apis SET status = next, updated_at = NOW()
        WHERE id = api AND status IS DISTINCT FROM next;
    RETURN NULL;
END;
$$;
CREATE TRIGGER sync_event_api_status
    AFTER INSERT OR DELETE ON event_api_deployments
    FOR EACH ROW EXECUTE FUNCTION sync_event_api_status();

-- The routes in place, found in each environment's configuration by their
-- label: also those an earlier deploy to another environment lost track
-- of. Their snapshot is the Event API as it is now.
INSERT INTO event_api_deployments (event_api_id, environment_id, route_ids, snapshot, deployed_at, deployed_by)
SELECT ea.id, gr.environment_id,
       jsonb_agg(gr.resource_id ORDER BY gr.resource_id),
       jsonb_build_object('slug', ea.slug, 'context_path', ea.context_path, 'plugins', ea.plugins,
                          'rest_produce', ea.rest_produce, 'rest_consume', ea.rest_consume,
                          'sse_enabled', ea.sse_enabled, 'websocket_enabled', ea.websocket_enabled),
       COALESCE(ea.deployed_at, NOW()), ea.deployed_by
FROM event_apis ea
JOIN gateway_resources gr ON gr.kind = 'routes'
    AND gr.value -> 'labels' ->> '_fuseone_event_api' = ea.id::text
GROUP BY ea.id, gr.environment_id;

-- Webhooks consume directly from the broker. A deployment can have no
-- routes at all, and the old record has no environment ID. Keep an active
-- webhook running with one route-free deployment in the default environment.
INSERT INTO event_api_deployments (event_api_id, environment_id, snapshot, deployed_at, deployed_by)
SELECT ea.id, e.id,
       jsonb_build_object('slug', ea.slug, 'context_path', ea.context_path, 'plugins', ea.plugins,
                          'rest_produce', false, 'rest_consume', false,
                          'sse_enabled', false, 'websocket_enabled', false),
       COALESCE(ea.deployed_at, NOW()), ea.deployed_by
FROM event_apis ea
CROSS JOIN environments e
WHERE e.is_default AND ea.status = 'active' AND ea.webhook_enabled
    AND NOT EXISTS (SELECT 1 FROM event_api_deployments d WHERE d.event_api_id = ea.id);

UPDATE event_apis ea SET status = CASE
        WHEN EXISTS (SELECT 1 FROM event_api_deployments d WHERE d.event_api_id = ea.id) THEN 'active'
        ELSE 'draft' END
    WHERE status IS DISTINCT FROM CASE
        WHEN EXISTS (SELECT 1 FROM event_api_deployments d WHERE d.event_api_id = ea.id) THEN 'active'
        ELSE 'draft' END;

-- A promotion is of an API or of an Event API.
ALTER TABLE promotion_requests
    ALTER COLUMN api_definition_id DROP NOT NULL,
    ADD COLUMN event_api_id UUID REFERENCES event_apis(id) ON DELETE CASCADE,
    ADD CONSTRAINT promotion_requests_subject_check
        CHECK (num_nonnulls(api_definition_id, event_api_id) = 1);
CREATE INDEX idx_promotion_requests_event_api ON promotion_requests (event_api_id)
    WHERE event_api_id IS NOT NULL;
