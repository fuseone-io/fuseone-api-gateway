-- A slug the client chooses names an API definition, so a declarative
-- client can create it and find it again (PUT /api/v1/apis/by-slug/{slug}).
-- Definitions are global: one per slug, and any number without one.
ALTER TABLE api_definitions ADD COLUMN IF NOT EXISTS slug TEXT
    CONSTRAINT api_definitions_slug_format CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$');

CREATE UNIQUE INDEX IF NOT EXISTS api_definitions_slug_key ON api_definitions (slug) WHERE slug IS NOT NULL;
