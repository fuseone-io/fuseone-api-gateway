DROP TRIGGER IF EXISTS plan_adhesion_keeps_consumers ON gateway_resources;
DROP TRIGGER IF EXISTS plan_adhesion_keeps_subscriptions ON subscriptions;
DROP TRIGGER IF EXISTS plan_adhesion_keeps_portal_plans ON api_plans;
DROP FUNCTION IF EXISTS plan_adhesion_dependencies();
