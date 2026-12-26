DROP TRIGGER IF EXISTS api_deployments_plan_moved ON api_deployments;
DROP TRIGGER IF EXISTS api_deployments_plan_added ON api_deployments;
DROP FUNCTION IF EXISTS api_deployments_mark_plans();
