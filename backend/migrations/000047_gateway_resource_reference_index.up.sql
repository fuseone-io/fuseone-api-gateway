-- A DELETE of an upstream, service, plugin config or consumer group checks
-- that no resource still names it: one index per reference field, so that
-- check is a lookup rather than a scan of every route (referrerQuery).
CREATE INDEX IF NOT EXISTS gateway_resources_ref_upstream_id
    ON gateway_resources (environment_id, kind, (value->>'upstream_id'), resource_id)
    WHERE value ? 'upstream_id';
CREATE INDEX IF NOT EXISTS gateway_resources_ref_service_id
    ON gateway_resources (environment_id, kind, (value->>'service_id'), resource_id)
    WHERE value ? 'service_id';
CREATE INDEX IF NOT EXISTS gateway_resources_ref_plugin_config_id
    ON gateway_resources (environment_id, kind, (value->>'plugin_config_id'), resource_id)
    WHERE value ? 'plugin_config_id';
CREATE INDEX IF NOT EXISTS gateway_resources_ref_group_id
    ON gateway_resources (environment_id, kind, (value->>'group_id'), resource_id)
    WHERE value ? 'group_id';
