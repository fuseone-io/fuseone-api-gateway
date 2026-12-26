-- A deployment added or removed changes where an API's subscriptions give
-- their plan: the groups of the consumers subscribed to it are marked to
-- reconcile in the same transaction (the new environment, the ones they
-- have a managed group in, the default one while the API is deployed
-- nowhere). A redeploy to the same environment marks nothing.
-- Serialize the choice of environments with concurrent subscriptions.
-- Lock the API before either trigger selects the other table. Under READ
-- COMMITTED the next query then sees the previous transaction's work.
CREATE FUNCTION subscriptions_lock_plan_api() RETURNS trigger AS $$
BEGIN
    PERFORM 1 FROM api_definitions
    WHERE id = NEW.api_definition_id FOR NO KEY UPDATE;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER subscriptions_lock_plan_api
    BEFORE INSERT OR UPDATE OF status, consumer_username, plan_id, api_definition_id
    ON subscriptions FOR EACH ROW EXECUTE FUNCTION subscriptions_lock_plan_api();

CREATE FUNCTION api_deployments_mark_plans() RETURNS trigger AS $$
DECLARE
    d   RECORD;
    sub RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        d := OLD;
    ELSE
        d := NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        PERFORM 1 FROM api_definitions
        WHERE id IN (NEW.api_definition_id, OLD.api_definition_id)
        ORDER BY id FOR NO KEY UPDATE;
    ELSE
        PERFORM 1 FROM api_definitions
        WHERE id = d.api_definition_id FOR NO KEY UPDATE;
    END IF;
    FOR sub IN
        SELECT DISTINCT consumer_username FROM subscriptions
        WHERE api_definition_id = d.api_definition_id AND plan_id <> ''
    LOOP
        PERFORM mark_consumer_plans_dirty(sub.consumer_username, d.api_definition_id);
    END LOOP;
    IF TG_OP = 'UPDATE' AND OLD.api_definition_id IS DISTINCT FROM NEW.api_definition_id THEN
        FOR sub IN
            SELECT DISTINCT consumer_username FROM subscriptions
            WHERE api_definition_id = OLD.api_definition_id AND plan_id <> ''
        LOOP
            PERFORM mark_consumer_plans_dirty(sub.consumer_username, OLD.api_definition_id);
        END LOOP;
    END IF;
    RETURN NULL;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER api_deployments_plan_added
    AFTER INSERT OR DELETE ON api_deployments FOR EACH ROW
    EXECUTE FUNCTION api_deployments_mark_plans();

CREATE TRIGGER api_deployments_plan_moved
    AFTER UPDATE ON api_deployments FOR EACH ROW
    WHEN (OLD.environment_id IS DISTINCT FROM NEW.environment_id
       OR OLD.api_definition_id IS DISTINCT FROM NEW.api_definition_id)
    EXECUTE FUNCTION api_deployments_mark_plans();

-- Deployments can already have moved between subscription approval and
-- this upgrade. Queue their current targets and any grants left behind.
-- Preserve ownership and in-flight intents for the normal reconciler.
DO $$
DECLARE
    sub RECORD;
BEGIN
    FOR sub IN
        SELECT DISTINCT consumer_username, api_definition_id
        FROM subscriptions
        WHERE status = 'active' AND plan_id <> ''
        ORDER BY consumer_username, api_definition_id
    LOOP
        PERFORM mark_consumer_plans_dirty(sub.consumer_username, sub.api_definition_id);
    END LOOP;
END
$$;
