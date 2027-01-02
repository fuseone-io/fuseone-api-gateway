-- A promotion carries the plans it was approved with, and a rollback gives
-- the target back the plans it held (000069 has the revision slots):
-- * the mode and the technical settings of the source's deployment, read
--   with its definition and plan revisions when the promotion is requested;
-- * the target's mode and settings, kept when the promotion is deployed.
-- NULL mode: not recorded (a promotion requested before this migration, or
-- from a source where the API was not deployed). An empty slot with a
-- recorded plans mode is a deployment serving no plan.
ALTER TABLE promotion_requests
    ADD COLUMN promoted_auth_mode TEXT
        CONSTRAINT promotion_requests_promoted_mode CHECK (promoted_auth_mode IN ('legacy', 'plans')),
    ADD COLUMN promoted_plan_settings JSONB,
    ADD COLUMN target_previous_auth_mode TEXT
        CONSTRAINT promotion_requests_previous_mode CHECK (target_previous_auth_mode IN ('legacy', 'plans')),
    ADD COLUMN target_previous_plan_settings JSONB,
    ADD CONSTRAINT promotion_requests_promoted_settings
        CHECK ((promoted_auth_mode = 'plans') = (promoted_plan_settings IS NOT NULL)),
    ADD CONSTRAINT promotion_requests_previous_settings
        CHECK ((target_previous_auth_mode = 'plans') = (target_previous_plan_settings IS NOT NULL));

-- A publication can deploy frozen settings, the promotion's or the
-- rollback's, set for its transaction in fuseone.frozen_plan_settings;
-- otherwise a redeploy captures the API's settings as they are, as in 000070.
CREATE OR REPLACE FUNCTION api_deployment_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    redeploy BOOLEAN;
    frozen TEXT;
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
        frozen := NULLIF(current_setting('fuseone.frozen_plan_settings', true), '');
        NEW.plan_settings_snapshot := COALESCE(frozen::jsonb, plan_settings_for_deploy(NEW.api_definition_id));
    ELSE
        NEW.plan_settings_snapshot := OLD.plan_settings_snapshot;
    END IF;
    RETURN NEW;
END
$$;
