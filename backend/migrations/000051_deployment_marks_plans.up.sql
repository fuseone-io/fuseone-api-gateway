-- A deployment added or removed changes where an API's subscriptions give
-- their plan: the groups of the consumers subscribed to it are marked to
-- reconcile in the same transaction (the new environment, the ones they
-- have a managed group in, the default one while the API is deployed
-- nowhere). A redeploy to the same environment marks nothing.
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
