-- The connection columns come back empty: what they held reached an
-- Admin API that is gone, and is not restored.
ALTER TABLE event_apis RENAME COLUMN plugins TO apisix_plugins;
ALTER TABLE event_apis RENAME COLUMN route_ids TO apisix_route_ids;
ALTER TABLE api_deployments RENAME COLUMN route_ids TO apisix_route_ids;
ALTER TABLE api_deployments RENAME COLUMN service_id TO apisix_service_id;
ALTER TABLE api_definitions RENAME COLUMN route_ids TO apisix_route_ids;
ALTER TABLE api_definitions RENAME COLUMN service_id TO apisix_service_id;

ALTER TABLE environments
    ADD COLUMN IF NOT EXISTS admin_url TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS api_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS control_url TEXT NOT NULL DEFAULT '';
