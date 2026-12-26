DROP TRIGGER IF EXISTS subscriptions_plan_deleted ON subscriptions;
DROP TRIGGER IF EXISTS subscriptions_plan_changed ON subscriptions;
DROP FUNCTION IF EXISTS subscriptions_mark_plans();
DROP FUNCTION IF EXISTS mark_consumer_plans_dirty(TEXT, UUID);
DROP TABLE IF EXISTS consumer_plan_grants;
