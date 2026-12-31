-- Removes what 000070 added. 000069 is left as it was.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM api_plan_adhesions) THEN
        RAISE EXCEPTION 'remove all plan adhesions before reverting 000070';
    END IF;
    IF EXISTS (SELECT 1 FROM plan_projection_resources) THEN
        RAISE EXCEPTION 'withdraw protected deployments and project their removal before reverting 000070';
    END IF;
END
$$;
DROP TRIGGER IF EXISTS api_deployment_plans_advance ON api_deployment_plans;
DROP FUNCTION IF EXISTS api_deployment_plans_advance();
DROP TRIGGER IF EXISTS api_plan_adhesions_advance ON api_plan_adhesions;
DROP FUNCTION IF EXISTS api_plan_adhesions_advance();
DROP TRIGGER IF EXISTS api_deployments_advance ON api_deployments;
DROP FUNCTION IF EXISTS api_deployments_advance();
DROP TRIGGER IF EXISTS api_deployment_revision ON api_deployments;
DROP FUNCTION IF EXISTS api_deployment_revision();
ALTER TABLE api_deployments DROP COLUMN IF EXISTS revision,
    DROP COLUMN IF EXISTS plan_settings_snapshot;
DROP FUNCTION IF EXISTS plan_settings_for_deploy(UUID);
DROP TABLE IF EXISTS plan_projection_resources;
ALTER TABLE plan_access_generations DROP COLUMN IF EXISTS incarnation;
