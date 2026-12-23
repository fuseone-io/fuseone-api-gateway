DROP TABLE IF EXISTS environment_log_engines;

UPDATE roles
SET permissions = (
    SELECT COALESCE(jsonb_agg(elem), '[]'::jsonb)
    FROM jsonb_array_elements(permissions) AS elem
    WHERE elem::text <> '"logs:read"'
)
WHERE name IN ('editor', 'viewer');
