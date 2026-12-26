ALTER TABLE environments DROP CONSTRAINT IF EXISTS environments_engine_check;
ALTER TABLE environments ADD CONSTRAINT environments_engine_check CHECK (engine IN ('apisix', 'fuseone-gw'));
ALTER TABLE environments ALTER COLUMN engine SET DEFAULT 'apisix';
