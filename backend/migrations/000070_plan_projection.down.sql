-- Removes what 000070 added. 000069 is left as it was.
DROP TRIGGER IF EXISTS api_plan_settings_advance ON api_plan_settings;
DROP FUNCTION IF EXISTS api_plan_settings_advance();
DROP TRIGGER IF EXISTS api_deployment_plans_advance ON api_deployment_plans;
DROP FUNCTION IF EXISTS api_deployment_plans_advance();
DROP TRIGGER IF EXISTS api_plan_adhesions_advance ON api_plan_adhesions;
DROP FUNCTION IF EXISTS api_plan_adhesions_advance();
DROP TRIGGER IF EXISTS api_deployments_advance ON api_deployments;
DROP FUNCTION IF EXISTS api_deployments_advance();
DROP TRIGGER IF EXISTS api_deployment_revision ON api_deployments;
DROP FUNCTION IF EXISTS api_deployment_revision();
ALTER TABLE api_deployments DROP COLUMN IF EXISTS revision;
