-- The gateway an environment's configuration is written to: 'apisix' (its
-- Admin API, recorded in gateway_resources for the data planes) or
-- 'fuseone-gw' (gateway_resources alone, streamed by the control plane: no
-- APISIX, and plugins only fuseone-gw has can be saved).
ALTER TABLE environments ADD COLUMN IF NOT EXISTS engine TEXT NOT NULL DEFAULT 'apisix';
ALTER TABLE environments DROP CONSTRAINT IF EXISTS environments_engine_check;
ALTER TABLE environments ADD CONSTRAINT environments_engine_check CHECK (engine IN ('apisix', 'fuseone-gw'));
