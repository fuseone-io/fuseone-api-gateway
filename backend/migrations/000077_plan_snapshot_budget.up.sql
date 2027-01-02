-- The plans snapshot of an environment must fit in 32 MiB, as stored and as
-- each data plane receives it. A write that would take it past that budget
-- is refused when it commits (plan_snapshot_budget); a write that does not
-- make it larger always goes through, so revocations, suspensions, closings
-- and recoveries never depend on the budget.
--
-- The size is the projector's and the control plane's, to the byte, from
-- the authoritative rows: the projection the write leads to, not the one
-- stored, so growth committed and not yet projected counts too.

-- Extra bytes of text in the snapshot's JSON: <, > and & and U+2028 and
-- U+2029 are escaped there.
CREATE FUNCTION plan_json_escapes(t TEXT) RETURNS BIGINT LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT 5 * (octet_length(t) - octet_length(translate(t, '<>&', '')))::bigint
         + ((octet_length(t) - octet_length(translate(t, U&'\2028\2029', ''))) / 3)::bigint * 3
$$;

-- Length of a JSON value as the snapshot encodes it: compact (jsonb prints
-- one space after each separator, and none elsewhere outside strings),
-- escaped as above; SQL NULL is null.
CREATE FUNCTION plan_json_len(j JSONB) RETURNS BIGINT LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE WHEN j IS NULL THEN 4 ELSE
        octet_length(t) - octet_length(regexp_replace(t, '"(?:[^"\\]|\\.)*"|[^ ]', '', 'g')) + plan_json_escapes(t)
    END
    FROM (SELECT j::text AS t) x
$$;

-- Length of a string as a JSON string of the snapshot; NULL is null.
CREATE FUNCTION plan_str_len(s TEXT) RETURNS BIGINT LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE WHEN s IS NULL THEN 4 ELSE octet_length(to_json(s)::text) + plan_json_escapes(s) END
$$;

-- Length of a time as the projection writes it (RFC 3339, UTC, trailing
-- zeros of the fraction dropped), with its quotes.
CREATE FUNCTION plan_stamp_len(t TIMESTAMPTZ) RETURNS BIGINT LANGUAGE sql STABLE STRICT PARALLEL SAFE AS $$
    SELECT 22 + CASE WHEN f = 0 THEN 0 ELSE 1 + length(rtrim(lpad(f::text, 6, '0'), '0')) END
    FROM (SELECT (extract(microseconds FROM t)::bigint % 1000000) AS f) x
$$;

-- Bytes of an unsigned protobuf varint.
CREATE FUNCTION plan_varint_len(n BIGINT) RETURNS BIGINT LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT CASE WHEN n < 128 THEN 1 WHEN n < 16384 THEN 2 WHEN n < 2097152 THEN 3
        WHEN n < 268435456 THEN 4 WHEN n < 34359738368 THEN 5 ELSE 10 END::bigint
$$;

-- The kinds a snapshot carries besides the plan kinds, as the backend
-- lists them (allKinds); a test keeps both lists equal.
CREATE FUNCTION plan_snapshot_kinds() RETURNS TEXT[] LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT ARRAY['routes', 'services', 'upstreams', 'consumers', 'plugin_configs',
        'global_rules', 'consumer_groups', 'ssls', 'plugin_metadata', 'secrets',
        'protos', 'stream_routes', 'platform_flows', 'waf_profiles', 'lists']
$$;

-- A plans message as a data plane receives it holds the configuration,
-- the environment's slug, a stream id and a lease: every counter at its
-- largest encoding.
CREATE FUNCTION plan_message_len(config BIGINT, slug BIGINT) RETURNS BIGINT LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT 11                                   -- revision
         + 1 + plan_varint_len(slug) + slug     -- environment
         + 1 + plan_varint_len(config) + config -- config
         + 38                                   -- stream
         + 11                                   -- access_generation
         + 84                                   -- lease: environment id and four counters
$$;

ALTER TABLE gateway_resources ADD COLUMN value_bytes BIGINT GENERATED ALWAYS AS (plan_json_len(value)) STORED;
ALTER TABLE plan_bound_routes ADD COLUMN value_bytes BIGINT GENERATED ALWAYS AS (plan_json_len(value)) STORED;

-- The size of env's plans snapshot once its projection lands: stored, as
-- the projector measures it, and as the largest message a data plane gets
-- (a plans stream gets the bound form of a route in place of its stub).
CREATE FUNCTION plan_snapshot_size(env UUID, OUT stored BIGINT, OUT message BIGINT)
LANGUAGE sql STABLE AS $$
WITH pairs AS (
    -- The effective (plan, revision) pairs of the deployments in plans mode.
    SELECT dp.api_definition_id AS api, dp.plan_id AS plan, dp.revision, p.security, p.status, r.body
    FROM api_deployment_plans dp
    JOIN api_deployments d ON d.id = dp.api_deployment_id
    JOIN plans p ON p.id = dp.plan_id
    JOIN plan_revisions r ON r.plan_id = dp.plan_id AND r.revision = dp.revision
    WHERE d.environment_id = env AND d.auth_mode = 'plans' AND p.status IN ('published', 'deprecated')
), frame AS (
    SELECT 2 + sum(octet_length(k) + 5) + count(*) - 1 AS n
    FROM unnest(plan_snapshot_kinds() || ARRAY['plan_manifests', 'plans', 'plan_access']) k
), generic AS (
    SELECT COALESCE(sum(b + n - 1), 0) AS n FROM (
        SELECT sum(value_bytes) AS b, count(*) AS n FROM gateway_resources
        WHERE environment_id = env AND kind = ANY(plan_snapshot_kinds()) GROUP BY kind) g
), bound AS (
    SELECT COALESCE(sum(GREATEST(b.value_bytes - g.value_bytes, 0)), 0) AS n
    FROM plan_bound_routes b JOIN gateway_resources g USING (environment_id, kind, resource_id)
    WHERE b.environment_id = env
), manifests AS (
    SELECT COALESCE(sum(m) + count(*) - 1, 0) AS n FROM (
        SELECT octet_length('{"id":,"deployment_id":,"deployment_revision":,"key_header":,"key_query":null,'
                || '"upstream_authorization":,"previous_key_headers":[],"filter":,"plans":[]}') + 2 * 38
            + length(d.revision::text)
            + plan_str_len(d.plan_settings_snapshot ->> 'key_header')
            + plan_str_len(d.plan_settings_snapshot ->> 'upstream_authorization')
            + plan_json_len(d.plan_settings_snapshot -> 'filter')
            + COALESCE((SELECT sum(octet_length('{"plan_id":,"revision":}') + 38 + length(x.revision::text)) + count(*) - 1
                FROM pairs x WHERE x.api = d.api_definition_id), 0) AS m
        FROM api_deployments d WHERE d.environment_id = env AND d.auth_mode = 'plans') m
), plans AS (
    SELECT COALESCE(sum(p) + count(*) - 1, 0) AS n FROM (
        SELECT octet_length('{"id":,"revision":,"api_id":,"security":,"status":,"filter":,"flows":}') + 2 * 38
            + length(x.revision::text) + plan_str_len(x.security) + plan_str_len(x.status)
            + plan_json_len(x.body -> 'filter')
            + CASE WHEN x.body -> 'flows' IS NULL OR x.body -> 'flows' = 'null'::jsonb THEN 2
                ELSE plan_json_len(x.body -> 'flows') END AS p
        FROM (SELECT DISTINCT ON (plan) * FROM pairs ORDER BY plan) x) p
), access AS (
    -- Each effective subscription of an api_key plan, with each live key
    -- whose interval keeps a full millisecond.
    SELECT COALESCE(sum(a) + count(*) - 1, 0) AS n FROM (
        SELECT octet_length('{"id":,"plan_id":,"application_id":,"api_id":,"keys":[]}') + 4 * 38
            + COALESCE((SELECT sum(octet_length('{"id":,"verifier":,"not_before":,"not_after":}') + 38
                        + plan_str_len(k.verifier) + plan_stamp_len(w.nb)
                        + CASE WHEN w.na IS NULL THEN 4 ELSE plan_stamp_len(w.na) END) + count(*) - 1
                FROM plan_keys k
                CROSS JOIN LATERAL (SELECT GREATEST(s.starts_at, k.created_at) AS nb,
                    LEAST(s.ends_at, k.expires_at, k.grace_until) AS na) w
                WHERE k.subscription_id = s.id AND k.revoked_at IS NULL
                  AND (w.na IS NULL OR date_trunc('milliseconds', w.nb)
                        + CASE WHEN date_trunc('milliseconds', w.nb) < w.nb THEN interval '1 millisecond' ELSE interval '0' END
                        < date_trunc('milliseconds', w.na))), 0) AS a
        FROM plan_subscriptions s
        JOIN applications ap ON ap.id = s.application_id AND ap.status = 'active'
        JOIN users u ON u.id = ap.owner_id AND u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL
        WHERE s.environment_id = env AND s.status = 'accepted'
          AND s.plan_id IN (SELECT plan FROM pairs WHERE security = 'api_key')) a
), total AS (
    SELECT frame.n + generic.n + manifests.n + plans.n + access.n AS n FROM frame, generic, manifests, plans, access
)
SELECT total.n::bigint, plan_message_len((total.n + bound.n)::bigint,
    COALESCE((SELECT octet_length(slug) FROM environments WHERE id = env), 0)::bigint)
FROM total, bound
$$;

-- What each environment's snapshot measured at its last checked write.
CREATE TABLE plan_snapshot_capacity (
    environment_id UUID PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    stored_bytes   BIGINT NOT NULL,
    message_bytes  BIGINT NOT NULL,
    checked_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- The budget, in bytes, of both sizes (inclusive).
CREATE FUNCTION plan_snapshot_budget() RETURNS BIGINT LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT 33554432::bigint
$$;

-- Once per environment and transaction, when it commits: measure the
-- snapshot the transaction leaves, under the environment's capacity row
-- (concurrent writers measure one after the other, each with the other's
-- rows), and refuse it if it grew past the budget. The projector changes
-- no size and is left out.
CREATE FUNCTION plan_snapshot_check() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    env UUID;
    done TEXT := COALESCE(current_setting('fuseone.plan_snapshot_checked', true), '');
    was_stored BIGINT;
    was_message BIGINT;
    s RECORD;
BEGIN
    IF TG_TABLE_NAME = 'environments' THEN
        env := NEW.id;
    ELSE
        env := NEW.environment_id;
    END IF;
    IF current_setting('fuseone.plan_projection', true) = 'on' OR position(env::text IN done) > 0 THEN
        RETURN NULL;
    END IF;
    INSERT INTO plan_snapshot_capacity (environment_id, stored_bytes, message_bytes)
    SELECT id, 0, 0 FROM environments WHERE id = env ON CONFLICT DO NOTHING;
    SELECT stored_bytes, message_bytes INTO was_stored, was_message
    FROM plan_snapshot_capacity WHERE environment_id = env FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL; -- the environment is being removed
    END IF;
    SELECT * INTO s FROM plan_snapshot_size(env);
    IF (s.stored > plan_snapshot_budget() AND s.stored > was_stored)
        OR (s.message > plan_snapshot_budget() AND s.message > was_message) THEN
        RAISE EXCEPTION 'the plans snapshot of the environment would exceed its budget'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_snapshot_budget',
                DETAIL = format('stored %s, message %s, budget %s bytes', s.stored, s.message, plan_snapshot_budget());
    END IF;
    UPDATE plan_snapshot_capacity SET stored_bytes = s.stored, message_bytes = s.message, checked_at = NOW()
    WHERE environment_id = env;
    PERFORM set_config('fuseone.plan_snapshot_checked', done || env::text || ',', true);
    RETURN NULL;
END
$$;

-- Every change of access advances desired; every change of configuration
-- advances the revision.
CREATE CONSTRAINT TRIGGER plan_snapshot_access AFTER INSERT OR UPDATE OF desired ON plan_access_generations
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_config AFTER INSERT OR UPDATE OF revision ON gateway_config_revisions
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_slug AFTER UPDATE OF slug ON environments
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.slug IS DISTINCT FROM NEW.slug) EXECUTE FUNCTION plan_snapshot_check();

INSERT INTO plan_snapshot_capacity (environment_id, stored_bytes, message_bytes)
SELECT e.id, s.stored, s.message FROM environments e, plan_snapshot_size(e.id) s;
