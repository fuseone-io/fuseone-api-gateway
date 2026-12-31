-- What the plan projection needs besides 000069: a revision of each
-- deployment, and the access generation advanced by every other change
-- that governs access in plans mode. Nothing here makes an API adhere.

------------------------------------------------------------------------
-- The deployment's own revision: 1 when written, one more on each
-- redeploy (a new definition, deployment time or mode), whoever writes it.
-- No writer sets it, an earlier binary included.
ALTER TABLE api_deployments ADD COLUMN revision BIGINT NOT NULL DEFAULT 1;

CREATE FUNCTION api_deployment_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.revision := 1;
    ELSIF (NEW.definition_snapshot, NEW.deployed_at, NEW.auth_mode)
            IS DISTINCT FROM (OLD.definition_snapshot, OLD.deployed_at, OLD.auth_mode) THEN
        NEW.revision := OLD.revision + 1;
    ELSE
        NEW.revision := OLD.revision;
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

-- The API's key source and filter, where it is deployed in plans mode.
CREATE FUNCTION api_plan_settings_advance() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    api UUID;
BEGIN
    IF TG_OP = 'DELETE' THEN
        api := OLD.api_definition_id;
    ELSE
        api := NEW.api_definition_id;
    END IF;
    IF TG_OP = 'UPDATE' AND (NEW.key_header, NEW.upstream_authorization, NEW.filter)
            IS NOT DISTINCT FROM (OLD.key_header, OLD.upstream_authorization, OLD.filter) THEN
        RETURN NULL;
    END IF;
    PERFORM plan_access_advance(ARRAY(
        SELECT environment_id FROM api_deployments WHERE api_definition_id = api AND auth_mode = 'plans'));
    RETURN NULL;
END
$$;
CREATE TRIGGER api_plan_settings_advance AFTER INSERT OR UPDATE OR DELETE ON api_plan_settings
    FOR EACH ROW EXECUTE FUNCTION api_plan_settings_advance();
