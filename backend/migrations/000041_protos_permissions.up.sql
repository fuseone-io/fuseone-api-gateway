-- grpc-transcode's protos: editors manage them, viewers read them
UPDATE roles
SET permissions = permissions || '["protos:read", "protos:write"]'::jsonb
WHERE name = 'editor' AND NOT permissions ? 'protos:read';

UPDATE roles
SET permissions = permissions || '["protos:read"]'::jsonb
WHERE name = 'viewer' AND NOT permissions ? 'protos:read';
