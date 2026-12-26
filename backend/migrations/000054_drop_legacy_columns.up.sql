-- The older gateway's columns.
--
-- The connection columns of an environment (admin_url, api_key,
-- control_url) and the older gateway's settings row only reached its
-- Admin API, which nothing calls since 000053. They are dropped: an
-- environment keeps its name, slug, colour, order, default and metrics URL.
--
-- The IDs an API, a deployment and an event API hold on the gateway are
-- live: they are renamed, never rewritten, so every value is kept.
ALTER TABLE environments
    DROP COLUMN IF EXISTS admin_url,
    DROP COLUMN IF EXISTS api_key,
    DROP COLUMN IF EXISTS control_url;

DELETE FROM system_settings WHERE key = 'apisix';

ALTER TABLE api_definitions RENAME COLUMN apisix_service_id TO service_id;
ALTER TABLE api_definitions RENAME COLUMN apisix_route_ids TO route_ids;
ALTER TABLE api_deployments RENAME COLUMN apisix_service_id TO service_id;
ALTER TABLE api_deployments RENAME COLUMN apisix_route_ids TO route_ids;
ALTER TABLE event_apis RENAME COLUMN apisix_route_ids TO route_ids;
ALTER TABLE event_apis RENAME COLUMN apisix_plugins TO plugins;
