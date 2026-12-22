UPDATE roles
SET permissions = (
    SELECT COALESCE(jsonb_agg(elem), '[]'::jsonb)
    FROM jsonb_array_elements(permissions) AS elem
    WHERE elem::text NOT IN ('"protos:read"', '"protos:write"')
)
WHERE name IN ('editor', 'viewer');
