DROP INDEX IF EXISTS api_definitions_slug_key;
ALTER TABLE api_definitions DROP COLUMN IF EXISTS slug;
