-- fuseone-gw is the only engine: an environment's configuration lives in
-- Postgres and the control plane streams it to the data planes.
--
-- The runner initializes the seed when it first adds the engine in
-- 000045. This final guard never changes an existing engine, even if a
-- previous release finished an interrupted installation.
-- Any environment still on 'apisix' stops the upgrade: move it on
-- the previous release first (README, "Moving off APISIX"), where its
-- Admin API still answers. Nothing here converts it: what the console
-- recorded of it may be incomplete, and private keys it never recorded
-- cannot be recovered.
DROP TABLE IF EXISTS schema_fresh_install;
DO $$
DECLARE
    pending TEXT;
BEGIN
    SELECT string_agg(quote_literal(slug), ', ' ORDER BY slug) INTO pending
    FROM environments WHERE engine = 'apisix';
    IF pending IS NOT NULL THEN
        RAISE EXCEPTION 'environments still on the apisix engine: %. Move them to fuseone-gw on the previous release (see Moving off APISIX in the README).', pending;
    END IF;
END
$$;

ALTER TABLE environments ALTER COLUMN engine SET DEFAULT 'fuseone-gw';
ALTER TABLE environments DROP CONSTRAINT IF EXISTS environments_engine_check;
ALTER TABLE environments ADD CONSTRAINT environments_engine_check CHECK (engine = 'fuseone-gw');
