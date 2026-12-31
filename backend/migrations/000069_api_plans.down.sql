-- Removes plans, applications, their subscriptions and keys, and the
-- columns 000069 added. The legacy model was never touched.
UPDATE roles SET permissions = permissions - 'plans:read' - 'plans:write' - 'applications:read'
    - 'applications:write' - 'plan_subscriptions:read' - 'plan_subscriptions:write' - 'plan_keys:write';

DROP TRIGGER IF EXISTS plan_owner_disabled ON users;
DROP TRIGGER IF EXISTS plan_owner_deleted ON users;
DROP TRIGGER IF EXISTS api_deployments_keep_plans_mode ON api_deployments;

DROP TABLE IF EXISTS api_plan_adhesions;
DROP TABLE IF EXISTS promotion_plan_revisions;
DROP TABLE IF EXISTS api_deployment_plans;
DROP TABLE IF EXISTS plan_access_generations;
DROP TABLE IF EXISTS plan_keys;
DROP TABLE IF EXISTS plan_subscriptions;
DROP TABLE IF EXISTS api_plan_settings;
-- Revisions go with their plans; the guard refuses a lone deletion.
DROP TABLE IF EXISTS plan_revisions;
DROP TABLE IF EXISTS plans;
DROP TABLE IF EXISTS applications;

DROP FUNCTION IF EXISTS api_deployments_keep_plans_mode();
DROP FUNCTION IF EXISTS plan_owner_changed();
DROP FUNCTION IF EXISTS applications_archived();
DROP FUNCTION IF EXISTS applications_guard();
DROP FUNCTION IF EXISTS plan_keys_guard();
DROP FUNCTION IF EXISTS plan_subscriptions_closed();
DROP FUNCTION IF EXISTS plan_subscriptions_guard();
DROP FUNCTION IF EXISTS plan_revisions_insert();
DROP FUNCTION IF EXISTS plan_revisions_guard();
DROP FUNCTION IF EXISTS plans_status_changed();
DROP FUNCTION IF EXISTS plans_delete_guard();
DROP FUNCTION IF EXISTS plans_insert_guard();
DROP FUNCTION IF EXISTS plans_guard();
DROP FUNCTION IF EXISTS plan_keys_advance();
DROP FUNCTION IF EXISTS plan_subscriptions_advance();
DROP FUNCTION IF EXISTS plan_api_environments(UUID);
DROP FUNCTION IF EXISTS plan_access_advance(UUID[]);

ALTER TABLE api_deployments DROP COLUMN IF EXISTS auth_mode;
ALTER TABLE environments
    DROP COLUMN IF EXISTS plans_offline_window_seconds,
    DROP COLUMN IF EXISTS plans_window_accepted_by,
    DROP COLUMN IF EXISTS plans_window_accepted_at;
