CREATE OR REPLACE FUNCTION api_deployment_revision() RETURNS trigger LANGUAGE plpgsql AS $$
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

ALTER TABLE promotion_requests
    DROP CONSTRAINT promotion_requests_previous_settings,
    DROP CONSTRAINT promotion_requests_promoted_settings,
    DROP COLUMN target_previous_plan_settings,
    DROP COLUMN target_previous_auth_mode,
    DROP COLUMN promoted_plan_settings,
    DROP COLUMN promoted_auth_mode;
