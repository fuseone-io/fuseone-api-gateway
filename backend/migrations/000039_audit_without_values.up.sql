-- Earlier versions recorded the whole body sent to the gateway in the audit
-- log: certificate private keys, consumer credentials, secret manager tokens,
-- plugin settings. Keep only which fields were sent. Their error messages
-- could repeat what the gateway refused: keep only that there was one.
UPDATE audit_logs
SET details = jsonb_build_object(
    'redacted', true,
    'fields', CASE WHEN jsonb_typeof(details) = 'object'
        THEN COALESCE((SELECT jsonb_agg(k ORDER BY k) FROM jsonb_object_keys(details) AS k), '[]'::jsonb)
        ELSE '[]'::jsonb END)
WHERE resource_type IN (
    'routes', 'services', 'upstreams', 'consumers', 'consumer_groups', 'ssls',
    'global_rules', 'plugin_configs', 'plugin_metadata', 'stream_routes',
    'secrets', 'platform_flows')
  AND details IS NOT NULL;

UPDATE audit_logs
SET error_message = 'redacted'
WHERE resource_type IN (
    'routes', 'services', 'upstreams', 'consumers', 'consumer_groups', 'ssls',
    'global_rules', 'plugin_configs', 'plugin_metadata', 'stream_routes',
    'secrets', 'secret_manager', 'platform_flows')
  AND error_message IS NOT NULL AND error_message <> '';
