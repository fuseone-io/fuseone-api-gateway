ALTER TABLE environments DROP CONSTRAINT IF EXISTS environments_engine_check;
ALTER TABLE environments DROP COLUMN IF EXISTS engine;
