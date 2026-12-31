-- What the plan projection needs besides 000069: a revision of each
-- deployment, and the access generation advanced by every other change
-- that governs access in plans mode. Nothing here makes an API adhere.

------------------------------------------------------------------------
-- The deployment's own revision: 1 when written, one more on each
-- redeploy (a new definition, deployment time or mode), whoever writes it.
-- No writer sets it, an earlier binary included.
ALTER TABLE api_deployments
    ADD COLUMN revision BIGINT NOT NULL DEFAULT 1,
    ADD COLUMN plan_settings_snapshot JSONB;
-- A counter alone cannot identify a new generation row after deletion.
ALTER TABLE plan_access_generations
    ADD COLUMN incarnation UUID NOT NULL DEFAULT gen_random_uuid();

-- A CP predating api-plans reads every kind in gateway_resources.
-- Derived values (including verifiers) must never appear in that query.
CREATE TABLE plan_projection_resources (
    environment_id UUID NOT NULL REFERENCES plan_access_generations(environment_id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('plan_manifests','plans','plan_access')),
    resource_id TEXT NOT NULL,
    value JSONB NOT NULL,
    revision BIGINT NOT NULL,
    PRIMARY KEY (environment_id, kind, resource_id)
);

-- An API's editable settings are captured on publication, like its definition.
-- A future rollback must supply the settings of the selected deployment.
CREATE FUNCTION plan_settings_for_deploy(api UUID) RETURNS JSONB LANGUAGE sql STABLE AS $$
    SELECT COALESCE(
        (SELECT jsonb_build_object('key_header', key_header,
                    'upstream_authorization', upstream_authorization, 'filter', filter)
         FROM api_plan_settings WHERE api_definition_id = api),
        '{"key_header":"apikey","upstream_authorization":"reserved","filter":null}'::jsonb)
$$;
UPDATE api_deployments SET plan_settings_snapshot = plan_settings_for_deploy(api_definition_id)
WHERE auth_mode = 'plans';
ALTER TABLE api_deployments ADD CONSTRAINT api_deployments_settings_mode
    CHECK ((auth_mode = 'plans') = (plan_settings_snapshot IS NOT NULL));

CREATE FUNCTION api_deployment_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    redeploy BOOLEAN;
BEGIN
    redeploy := TG_OP = 'INSERT' OR
        (NEW.id, NEW.api_definition_id, NEW.environment_id, NEW.definition_snapshot,
         NEW.deployed_at, NEW.auth_mode, NEW.service_id, NEW.route_ids)
        IS DISTINCT FROM
        (OLD.id, OLD.api_definition_id, OLD.environment_id, OLD.definition_snapshot,
         OLD.deployed_at, OLD.auth_mode, OLD.service_id, OLD.route_ids);
    IF TG_OP = 'INSERT' THEN
        NEW.revision := 1;
    ELSIF redeploy THEN
        NEW.revision := OLD.revision + 1;
    ELSE
        NEW.revision := OLD.revision;
    END IF;
    IF NEW.auth_mode <> 'plans' THEN
        NEW.plan_settings_snapshot := NULL;
    ELSIF redeploy THEN
        NEW.plan_settings_snapshot := plan_settings_for_deploy(NEW.api_definition_id);
    ELSE
        NEW.plan_settings_snapshot := OLD.plan_settings_snapshot;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER api_deployment_revision BEFORE INSERT OR UPDATE ON api_deployments
    FOR EACH ROW EXECUTE FUNCTION api_deployment_revision();

------------------------------------------------------------------------
-- Access generations. Each advances the environments it changes, last in
-- the row change, through plan_access_advance (environment id order).

-- A deployment in plans mode written, redeployed, switched or removed.
CREATE FUNCTION api_deployments_advance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.auth_mode = 'plans' THEN
            PERFORM plan_access_advance(ARRAY[NEW.environment_id]);
        END IF;
    ELSIF TG_OP = 'DELETE' THEN
        IF OLD.auth_mode = 'plans' THEN
            PERFORM plan_access_advance(ARRAY[OLD.environment_id]);
        END IF;
    ELSIF (OLD.auth_mode = 'plans' OR NEW.auth_mode = 'plans')
            AND (NEW.revision, NEW.environment_id) IS DISTINCT FROM (OLD.revision, OLD.environment_id) THEN
        PERFORM plan_access_advance(ARRAY[OLD.environment_id, NEW.environment_id]);
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER api_deployments_advance AFTER INSERT OR UPDATE OR DELETE ON api_deployments
    FOR EACH ROW EXECUTE FUNCTION api_deployments_advance();

-- Adhering, or leaving.
CREATE FUNCTION api_plan_adhesions_advance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM plan_access_advance(ARRAY[NEW.environment_id]);
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM plan_access_advance(ARRAY[OLD.environment_id]);
    ELSE
        PERFORM plan_access_advance(ARRAY[OLD.environment_id, NEW.environment_id]);
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER api_plan_adhesions_advance AFTER INSERT OR UPDATE OR DELETE ON api_plan_adhesions
    FOR EACH ROW EXECUTE FUNCTION api_plan_adhesions_advance();

-- The (plan, revision) pairs a deployment serves. A pair removed with its
-- deployment finds none: the deployment advanced already.
CREATE FUNCTION api_deployment_plans_advance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM plan_access_advance(ARRAY(
        SELECT environment_id FROM api_deployments
        WHERE id IN (CASE WHEN TG_OP <> 'INSERT' THEN OLD.api_deployment_id END,
                     CASE WHEN TG_OP <> 'DELETE' THEN NEW.api_deployment_id END)));
    RETURN NULL;
END
$$;
CREATE TRIGGER api_deployment_plans_advance AFTER INSERT OR UPDATE OR DELETE ON api_deployment_plans
    FOR EACH ROW EXECUTE FUNCTION api_deployment_plans_advance();

-- Initialize pre-existing protected environments, including those whose
-- only effective resource will be a manifest with zero plans.
SELECT plan_access_advance(ARRAY(
    SELECT environment_id FROM api_deployments WHERE auth_mode = 'plans'
    UNION SELECT environment_id FROM api_plan_adhesions));
