-- The plans snapshot of an environment must fit in 32 MiB, as stored and as
-- each data plane receives it. A write that can make it larger is measured
-- when it commits, and refused if it would leave the snapshot past that
-- budget (plan_snapshot_budget). Writes that cannot make it larger are
-- never measured nor refused: revocations, pauses, closings, removals, and
-- every recovery from a snapshot over the budget.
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
-- Stable, as to_json is, and so inlined where it is called.
CREATE FUNCTION plan_str_len(s TEXT) RETURNS BIGINT LANGUAGE sql STABLE PARALLEL SAFE AS $$
    SELECT CASE WHEN s IS NULL THEN 4 ELSE octet_length(to_json(s)::text) + plan_json_escapes(s) END
$$;

-- Length of a time as the projection writes it (RFC 3339, UTC, trailing
-- zeros of the fraction dropped), with its quotes; NULL for NULL, though
-- not declared strict, so that it is inlined where it is called.
CREATE FUNCTION plan_stamp_len(t TIMESTAMPTZ) RETURNS BIGINT LANGUAGE sql STABLE PARALLEL SAFE AS $$
    SELECT 22 + CASE WHEN extract(microseconds FROM t)::bigint % 1000000 = 0 THEN 0
        ELSE 1 + length(rtrim(lpad((extract(microseconds FROM t)::bigint % 1000000)::text, 6, '0'), '0')) END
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
-- Hash and merge joins only: its cost stays linear whatever the planner's
-- statistics, as after a bulk write. Without JIT: the cost the planner
-- gives a disabled nested loop would otherwise compile each measure.
CREATE FUNCTION plan_snapshot_size(env UUID, OUT stored BIGINT, OUT message BIGINT)
LANGUAGE sql STABLE SET enable_nestloop = off SET jit = off AS $$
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
), owners AS (
    SELECT u.id FROM users u WHERE u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL
), subs AS (
    -- Each effective subscription of an api_key plan.
    SELECT s.id, s.starts_at, s.ends_at FROM plan_subscriptions s
    JOIN applications ap ON ap.id = s.application_id AND ap.status = 'active'
    WHERE s.environment_id = env AND s.status = 'accepted' AND ap.owner_id IN (SELECT id FROM owners)
      AND s.plan_id IN (SELECT plan FROM pairs WHERE security = 'api_key')
), keys AS (
    -- Each live key of one, whose interval keeps a full millisecond.
    SELECT w.sid, sum(octet_length('{"id":,"verifier":,"not_before":,"not_after":}') + 38
            + plan_str_len(w.verifier) + plan_stamp_len(w.nb)
            + CASE WHEN w.na IS NULL THEN 4 ELSE plan_stamp_len(w.na) END) + count(*) - 1 AS n
    FROM (SELECT s.id AS sid, k.verifier, GREATEST(s.starts_at, k.created_at) AS nb,
            LEAST(s.ends_at, k.expires_at, k.grace_until) AS na
        FROM subs s JOIN plan_keys k ON k.subscription_id = s.id AND k.revoked_at IS NULL) w
    WHERE w.na IS NULL OR date_trunc('milliseconds', w.nb)
        + CASE WHEN date_trunc('milliseconds', w.nb) < w.nb THEN interval '1 millisecond' ELSE interval '0' END
        < date_trunc('milliseconds', w.na)
    GROUP BY w.sid
), access AS (
    SELECT COALESCE(sum(octet_length('{"id":,"plan_id":,"application_id":,"api_id":,"keys":[]}') + 4 * 38
        + COALESCE(k.n, 0)) + count(*) - 1, 0) AS n
    FROM subs s LEFT JOIN keys k ON k.sid = s.id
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

-- When a transaction that can make a snapshot larger commits, once per
-- environment: measure what it leaves under the environment's capacity row
-- (concurrent writers measure one after the other, each with the rows of
-- those before it) and refuse it past the budget. The projector is left
-- out: it changes no size counted here.
CREATE FUNCTION plan_snapshot_check() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    envs UUID[];
    env UUID;
    done TEXT := COALESCE(current_setting('fuseone.plan_snapshot_checked', true), '');
    size RECORD;
BEGIN
    IF current_setting('fuseone.plan_projection', true) = 'on' THEN
        RETURN NULL;
    END IF;
    CASE TG_TABLE_NAME
    WHEN 'environments' THEN
        envs := ARRAY[NEW.id];
    WHEN 'plan_keys' THEN
        envs := ARRAY(SELECT environment_id FROM plan_subscriptions WHERE id = NEW.subscription_id);
    WHEN 'api_deployment_plans' THEN
        envs := ARRAY(SELECT environment_id FROM api_deployments WHERE id = NEW.api_deployment_id);
    WHEN 'plans' THEN
        envs := plan_api_environments(NEW.api_definition_id);
    WHEN 'users' THEN
        envs := ARRAY(SELECT DISTINCT s.environment_id FROM plan_subscriptions s
            JOIN applications a ON a.id = s.application_id WHERE a.owner_id = NEW.id);
    ELSE
        envs := ARRAY[NEW.environment_id];
    END CASE;
    FOR env IN SELECT DISTINCT e FROM unnest(envs) e WHERE e IS NOT NULL ORDER BY 1 LOOP
        CONTINUE WHEN position(env::text IN done) > 0;
        INSERT INTO plan_snapshot_capacity (environment_id, stored_bytes, message_bytes)
        SELECT id, 0, 0 FROM environments WHERE id = env ON CONFLICT DO NOTHING;
        PERFORM 1 FROM plan_snapshot_capacity WHERE environment_id = env FOR UPDATE;
        CONTINUE WHEN NOT FOUND; -- the environment is being removed
        SELECT * INTO size FROM plan_snapshot_size(env);
        IF size.stored > plan_snapshot_budget() OR size.message > plan_snapshot_budget() THEN
            RAISE EXCEPTION 'the plans snapshot of the environment would exceed its budget'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_snapshot_budget',
                    DETAIL = format('stored %s, message %s, budget %s bytes', size.stored, size.message, plan_snapshot_budget());
        END IF;
        UPDATE plan_snapshot_capacity SET stored_bytes = size.stored, message_bytes = size.message, checked_at = NOW()
        WHERE environment_id = env;
        done := done || env::text || ',';
        PERFORM set_config('fuseone.plan_snapshot_checked', done, true);
    END LOOP;
    RETURN NULL;
END
$$;

-- What can make a snapshot larger: a resource written or grown, a bound
-- form, a longer slug; a subscription that becomes or stays effective with
-- another window; a key issued, or given an end; a plan that becomes or
-- stays effective; a deployment or its pairs written; an owner enabled
-- again.
CREATE CONSTRAINT TRIGGER plan_snapshot_resource_new AFTER INSERT ON gateway_resources
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_resource AFTER UPDATE ON gateway_resources
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.value_bytes > OLD.value_bytes OR NEW.kind IS DISTINCT FROM OLD.kind
        OR NEW.environment_id IS DISTINCT FROM OLD.environment_id) EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_bound_new AFTER INSERT ON plan_bound_routes
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_bound AFTER UPDATE ON plan_bound_routes
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.value_bytes > OLD.value_bytes) EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_slug AFTER UPDATE OF slug ON environments
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (octet_length(NEW.slug) > octet_length(OLD.slug)) EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_subscription_new AFTER INSERT ON plan_subscriptions
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.status = 'accepted') EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_subscription AFTER UPDATE ON plan_subscriptions
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.status = 'accepted' AND (OLD.status <> 'accepted'
        OR (NEW.starts_at, NEW.ends_at) IS DISTINCT FROM (OLD.starts_at, OLD.ends_at)))
    EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_key_new AFTER INSERT ON plan_keys
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.revoked_at IS NULL) EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_key AFTER UPDATE ON plan_keys
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.revoked_at IS NULL AND (NEW.created_at, NEW.expires_at, NEW.grace_until, NEW.verifier)
        IS DISTINCT FROM (OLD.created_at, OLD.expires_at, OLD.grace_until, OLD.verifier))
    EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_plan AFTER UPDATE OF status ON plans
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.status IN ('published', 'deprecated') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_deployment AFTER INSERT OR UPDATE ON api_deployments
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.auth_mode = 'plans') EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_pairs AFTER INSERT OR UPDATE ON api_deployment_plans
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plan_snapshot_check();
CREATE CONSTRAINT TRIGGER plan_snapshot_owner AFTER UPDATE OF is_active ON users
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (NEW.is_active AND NOT OLD.is_active) EXECUTE FUNCTION plan_snapshot_check();

INSERT INTO plan_snapshot_capacity (environment_id, stored_bytes, message_bytes)
SELECT e.id, s.stored, s.message FROM environments e, plan_snapshot_size(e.id) s;
