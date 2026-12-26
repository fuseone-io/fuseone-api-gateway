-- The environment of each metrics row: the one whose metrics URL lists
-- the scraped source. Two environments can share a route ID (and a
-- consumer), so the environment is part of every tier's key. A source no
-- environment claims, and every row recorded before this migration, is
-- the nil UUID.
DO $$
DECLARE
    t   TEXT;
    con TEXT;
    key TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['metrics_1m', 'metrics_1h', 'metrics_1d',
                             'ai_token_metrics_1m', 'ai_token_metrics_1h', 'ai_token_metrics_1d']
    LOOP
        EXECUTE format('ALTER TABLE %I ADD COLUMN environment_id UUID NOT NULL
                        DEFAULT ''00000000-0000-0000-0000-000000000000''', t);
        FOR con IN
            SELECT conname FROM pg_constraint
            WHERE conrelid = t::regclass AND contype = 'u'
        LOOP
            EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', t, con);
        END LOOP;
        IF t LIKE 'ai_%' THEN
            key := 'ts, environment_id, route_id, consumer_name, provider, model';
        ELSE
            key := 'ts, environment_id, route_id, consumer_name';
        END IF;
        EXECUTE format('ALTER TABLE %I ADD CONSTRAINT %I UNIQUE (%s)', t, t || '_env_key', key);
    END LOOP;
END
$$;
