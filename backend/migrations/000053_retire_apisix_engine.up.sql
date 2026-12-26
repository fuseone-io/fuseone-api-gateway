-- fuseone-gw is the only engine: an environment's configuration lives in
-- Postgres and the control plane streams it to the data planes.
--
-- A new database seeded its default environment on 'apisix' (000013, with
-- the engine default of 000045): the fresh-install mark the migration
-- runner left (schema_fresh_install, the time the install began) proves
-- it was made by this install, and only that environment moves. The mark
-- is consumed here.
--
-- Any other environment still on 'apisix' stops the upgrade: move it on
-- the previous release first (README, "Moving off APISIX"), where its
-- Admin API still answers. Nothing here converts it: what the console
-- recorded of it may be incomplete, and private keys it never recorded
-- cannot be recovered.
DO $$
DECLARE
    began   TIMESTAMPTZ;
    pending TEXT;
BEGIN
    IF to_regclass('schema_fresh_install') IS NOT NULL THEN
        DELETE FROM schema_fresh_install RETURNING started_at INTO began;
        DROP TABLE schema_fresh_install;
    END IF;
    IF began IS NOT NULL THEN
        UPDATE environments SET engine = 'fuseone-gw', updated_at = now()
        WHERE engine = 'apisix' AND slug = 'default' AND is_default AND created_at >= began;
    END IF;

    SELECT string_agg(quote_literal(slug), ', ' ORDER BY slug) INTO pending
    FROM environments WHERE engine = 'apisix';
    IF pending IS NOT NULL THEN
        RAISE EXCEPTION 'environments still on the apisix engine: %', pending
            USING HINT = 'Move them to fuseone-gw on the previous release before upgrading (see "Moving off APISIX" in the README).';
    END IF;
END
$$;

ALTER TABLE environments ALTER COLUMN engine SET DEFAULT 'fuseone-gw';
ALTER TABLE environments DROP CONSTRAINT IF EXISTS environments_engine_check;
ALTER TABLE environments ADD CONSTRAINT environments_engine_check CHECK (engine = 'fuseone-gw');
