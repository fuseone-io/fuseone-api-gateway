-- Plans owned by an API, applications that subscribe to them, and the keys
-- of those subscriptions. Nothing here touches the legacy model (consumer
-- groups, subscriptions, api_plans, portal_credentials): an API keeps it
-- until it adheres to plans in an environment, and no adhesion is possible
-- yet (api_plan_adhesions stays empty until the gateway enforces plans).
--
-- Three lifetimes, kept apart:
--  * a plan's technical rules: immutable revisions (plan_revisions), chosen
--    per environment by a deployment;
--  * current access: applications, subscriptions, keys and the plan's status,
--    never restored by a rollback, a promotion or a restore;
--  * what the gateway serves: derived from both (later, by the control plane).
-- Every change that can alter access advances the environment's desired
-- access generation in the same transaction (plan_access_generations).

-- An application: who consumes. Its owner is a person or a service account
-- (users.kind); the kind is read from the owner, never stored twice.
CREATE TABLE applications (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug        TEXT NOT NULL
        CONSTRAINT applications_slug_format CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$'),
    name        TEXT NOT NULL CONSTRAINT applications_name_valid CHECK (length(btrim(name)) BETWEEN 1 AND 255),
    description TEXT NOT NULL DEFAULT '',
    -- NULL only once the owner was deleted, and then the application is archived.
    owner_id    UUID REFERENCES users(id) ON DELETE SET NULL,
    status      TEXT NOT NULL DEFAULT 'active'
        CONSTRAINT applications_status_valid CHECK (status IN ('active', 'archived')),
    -- A legacy consumer this application stands for, for a later migration.
    -- It never grants anything.
    legacy_consumer TEXT,
    version     BIGINT NOT NULL DEFAULT 1,
    created_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    archived_at TIMESTAMPTZ,
    CONSTRAINT applications_slug_key UNIQUE (slug),
    CONSTRAINT applications_owner_kept CHECK (owner_id IS NOT NULL OR status = 'archived'),
    CONSTRAINT applications_archived_at CHECK ((status = 'archived') = (archived_at IS NOT NULL))
);
CREATE INDEX applications_owner_idx ON applications (owner_id);

-- A plan of an API. The offer (name, description, characteristics,
-- position, validation, status) is current state: editing its text changes
-- no rule, no revision and no access. The technical rules live in the
-- draft and, frozen, in plan_revisions. The security type is fixed once the
-- plan was first published: a public plan never becomes protected, nor the
-- reverse, by an edit or a rollback.
CREATE TABLE plans (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    api_definition_id UUID NOT NULL REFERENCES api_definitions(id) ON DELETE CASCADE,
    slug              TEXT NOT NULL
        CONSTRAINT plans_slug_format CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$'),
    security          TEXT NOT NULL
        CONSTRAINT plans_security_valid CHECK (security IN ('keyless', 'api_key')),
    status            TEXT NOT NULL DEFAULT 'staging'
        CONSTRAINT plans_status_valid CHECK (status IN ('staging', 'published', 'deprecated', 'closed')),
    validation        TEXT NOT NULL DEFAULT 'manual'
        CONSTRAINT plans_validation_valid CHECK (validation IN ('auto', 'manual')),
    name              TEXT NOT NULL CONSTRAINT plans_name_valid CHECK (length(btrim(name)) BETWEEN 1 AND 255),
    description       TEXT NOT NULL DEFAULT '',
    characteristics   JSONB NOT NULL DEFAULT '[]'
        CONSTRAINT plans_characteristics_array CHECK (jsonb_typeof(characteristics) = 'array'),
    position          INT NOT NULL DEFAULT 0,
    -- The technical rules being edited: filter and flows.
    draft             JSONB NOT NULL DEFAULT '{}'
        CONSTRAINT plans_draft_object CHECK (jsonb_typeof(draft) = 'object'),
    -- The latest frozen revision, if any.
    latest_revision   INT,
    published_once    BOOLEAN NOT NULL DEFAULT FALSE,
    -- Strong ETag: any change of the row, status included.
    version           BIGINT NOT NULL DEFAULT 1,
    -- Only the text of the offer.
    offer_version     BIGINT NOT NULL DEFAULT 1,
    created_by        UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    closed_at         TIMESTAMPTZ,
    CONSTRAINT plans_api_slug_key UNIQUE (api_definition_id, slug),
    -- For subscriptions' composite reference (API, plan).
    CONSTRAINT plans_api_id_key UNIQUE (api_definition_id, id),
    CONSTRAINT plans_closed_at CHECK ((status = 'closed') = (closed_at IS NOT NULL)),
    CONSTRAINT plans_published_revision CHECK (status = 'staging' OR latest_revision IS NOT NULL OR status = 'closed')
);

-- Keyless is public: one published keyless plan per API.
CREATE UNIQUE INDEX plans_one_keyless_key ON plans (api_definition_id)
    WHERE security = 'keyless' AND status = 'published';

-- A frozen revision of a plan's technical rules. Never changed; removed
-- only with its plan (and a plan with references cannot go, see below).
CREATE TABLE plan_revisions (
    plan_id    UUID NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
    revision   INT NOT NULL CONSTRAINT plan_revisions_positive CHECK (revision > 0),
    security   TEXT NOT NULL,
    body       JSONB NOT NULL CONSTRAINT plan_revisions_body_object CHECK (jsonb_typeof(body) = 'object'),
    -- SHA-256 of the canonical body, so an identical draft makes no revision.
    body_hash  TEXT NOT NULL CONSTRAINT plan_revisions_hash_format CHECK (body_hash ~ '^[0-9a-f]{64}$'),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (plan_id, revision)
);

-- Settings of an API for plans, fixed by each deployment: the header the key
-- comes in, the API's own mandatory filter, and whether Authorization goes to
-- the upstream ('passthrough') or is reserved ('reserved', the default).
CREATE TABLE api_plan_settings (
    api_definition_id UUID PRIMARY KEY REFERENCES api_definitions(id) ON DELETE CASCADE,
    key_header        TEXT NOT NULL DEFAULT 'apikey'
        CONSTRAINT api_plan_settings_header_format CHECK (key_header ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    upstream_authorization TEXT NOT NULL DEFAULT 'reserved'
        CONSTRAINT api_plan_settings_authorization_valid CHECK (upstream_authorization IN ('reserved', 'passthrough')),
    filter            JSONB,
    version           BIGINT NOT NULL DEFAULT 1,
    updated_by        UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A subscription: an application on a plan of an API, in one environment.
-- Access is explicit per environment; a promotion carries rules, never
-- access. One open subscription per application, API and environment.
CREATE TABLE plan_subscriptions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    api_definition_id UUID NOT NULL,
    plan_id           UUID NOT NULL,
    application_id    UUID NOT NULL REFERENCES applications(id),
    environment_id    UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    status            TEXT NOT NULL DEFAULT 'pending'
        CONSTRAINT plan_subscriptions_status_valid
        CHECK (status IN ('pending', 'accepted', 'paused', 'rejected', 'closed')),
    -- [starts_at, ends_at)
    starts_at         TIMESTAMPTZ,
    ends_at           TIMESTAMPTZ,
    request_comment   TEXT NOT NULL DEFAULT '',
    requested_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    decided_by        UUID REFERENCES users(id) ON DELETE SET NULL,
    decided_at        TIMESTAMPTZ,
    closed_at         TIMESTAMPTZ,
    close_reason      TEXT,
    version           BIGINT NOT NULL DEFAULT 1,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT plan_subscriptions_plan_fkey FOREIGN KEY (api_definition_id, plan_id)
        REFERENCES plans (api_definition_id, id) ON DELETE CASCADE,
    CONSTRAINT plan_subscriptions_window CHECK (starts_at IS NULL OR ends_at IS NULL OR ends_at > starts_at),
    CONSTRAINT plan_subscriptions_closed_at CHECK ((status IN ('rejected', 'closed')) = (closed_at IS NOT NULL))
);
CREATE UNIQUE INDEX plan_subscriptions_open_key ON plan_subscriptions
    (application_id, api_definition_id, environment_id)
    WHERE status IN ('pending', 'accepted', 'paused');
CREATE INDEX plan_subscriptions_plan_idx ON plan_subscriptions (plan_id);
CREATE INDEX plan_subscriptions_env_idx ON plan_subscriptions (environment_id);

-- A key of a subscription. Only its verifier is kept: 'sha256:v1:' and the
-- hex SHA-256 of the whole ASCII token. The token is shown once, when
-- issued. The hint is the token's last four characters. A key grants its
-- own subscription only. Its end is the least of expires_at, grace_until and
-- revoked_at; revocation is terminal and cancels any grace.
CREATE TABLE plan_keys (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id UUID NOT NULL REFERENCES plan_subscriptions(id) ON DELETE CASCADE,
    verifier        TEXT NOT NULL
        CONSTRAINT plan_keys_verifier_format CHECK (verifier ~ '^sha256:v1:[0-9a-f]{64}$'),
    hint            TEXT NOT NULL CONSTRAINT plan_keys_hint_format CHECK (hint ~ '^[A-Za-z0-9_-]{4}$'),
    created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ,
    -- Set when another key replaced this one in a planned rotation.
    grace_until     TIMESTAMPTZ,
    replaced_by     UUID,
    revoked_at      TIMESTAMPTZ,
    revoked_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    revoked_reason  TEXT,
    CONSTRAINT plan_keys_verifier_key UNIQUE (verifier),
    CONSTRAINT plan_keys_subscription_id_key UNIQUE (subscription_id, id),
    CONSTRAINT plan_keys_same_subscription FOREIGN KEY (subscription_id, replaced_by)
        REFERENCES plan_keys (subscription_id, id),
    CONSTRAINT plan_keys_not_self CHECK (replaced_by IS DISTINCT FROM id),
    CONSTRAINT plan_keys_replacement CHECK ((replaced_by IS NULL) = (grace_until IS NULL)),
    CONSTRAINT plan_keys_revocation CHECK ((revoked_at IS NULL) = (revoked_reason IS NULL))
);
CREATE INDEX plan_keys_subscription_idx ON plan_keys (subscription_id);

-- The access generation of each environment. desired advances in the
-- transaction of any change that can alter access; materialized is what the
-- projection served to the gateway was computed from (written later, by the
-- control plane's projection). A lease is renewed only for the generation
-- that is both desired and confirmed.
CREATE TABLE plan_access_generations (
    environment_id UUID PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    desired        BIGINT NOT NULL DEFAULT 0,
    materialized   BIGINT NOT NULL DEFAULT 0,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT plan_access_generations_order CHECK (materialized <= desired)
);

-- How long a gateway may admit new calls of adhering APIs on what it last
-- confirmed, once an operator accepted it for the environment. NULL: not
-- accepted, and no API of the environment can adhere.
ALTER TABLE environments
    ADD COLUMN plans_offline_window_seconds INT
        CONSTRAINT environments_plans_window_range
        CHECK (plans_offline_window_seconds BETWEEN 300 AND 86400),
    ADD COLUMN plans_window_accepted_by UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN plans_window_accepted_at TIMESTAMPTZ;

-- The mode of a deployment: 'legacy' (consumers and consumer groups) or
-- 'plans'. A writer that does not know the column leaves 'legacy'.
ALTER TABLE api_deployments
    ADD COLUMN auth_mode TEXT NOT NULL DEFAULT 'legacy'
        CONSTRAINT api_deployments_auth_mode_valid CHECK (auth_mode IN ('legacy', 'plans'));

-- The plan revisions a deployment serves, and those a promotion carries or
-- would restore. They keep the revisions from going.
-- Both ends must refer to the same API. Keep the original insert shape:
-- the trigger derives the API from the plan and both FKs enforce it.
ALTER TABLE api_deployments ADD CONSTRAINT api_deployments_plan_api_key UNIQUE (id, api_definition_id);
ALTER TABLE promotion_requests ADD CONSTRAINT promotion_requests_plan_api_key UNIQUE (id, api_definition_id);

CREATE TABLE api_deployment_plans (
    api_definition_id UUID NOT NULL,
    api_deployment_id UUID NOT NULL,
    FOREIGN KEY (api_deployment_id, api_definition_id)
        REFERENCES api_deployments (id, api_definition_id) ON DELETE CASCADE,
    plan_id           UUID NOT NULL,
    revision          INT NOT NULL,
    PRIMARY KEY (api_deployment_id, plan_id),
    CONSTRAINT api_deployment_plans_revision_fkey FOREIGN KEY (plan_id, revision)
        REFERENCES plan_revisions (plan_id, revision)
);
CREATE TABLE promotion_plan_revisions (
    api_definition_id UUID NOT NULL,
    promotion_request_id UUID NOT NULL,
    FOREIGN KEY (promotion_request_id, api_definition_id)
        REFERENCES promotion_requests (id, api_definition_id) ON DELETE CASCADE,
    slot                 TEXT NOT NULL CONSTRAINT promotion_plan_revisions_slot CHECK (slot IN ('promoted', 'target_previous')),
    plan_id              UUID NOT NULL,
    revision             INT NOT NULL,
    PRIMARY KEY (promotion_request_id, slot, plan_id),
    CONSTRAINT promotion_plan_revisions_revision_fkey FOREIGN KEY (plan_id, revision)
        REFERENCES plan_revisions (plan_id, revision)
);

CREATE FUNCTION plan_revision_api() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT api_definition_id INTO NEW.api_definition_id FROM plans WHERE id = NEW.plan_id;
    RETURN NEW;
END
$$;
CREATE TRIGGER api_deployment_plan_api BEFORE INSERT OR UPDATE ON api_deployment_plans
    FOR EACH ROW EXECUTE FUNCTION plan_revision_api();
CREATE TRIGGER promotion_plan_api BEFORE INSERT OR UPDATE ON promotion_plan_revisions
    FOR EACH ROW EXECUTE FUNCTION plan_revision_api();

-- An API in an environment that adhered to plans. Once there, it stays in
-- plans mode: no deployment of it there may be 'legacy', whoever writes it,
-- an earlier binary or a rollback to a snapshot from before the adhesion.
-- Going back is a separate, explicit operation that removes this row.
CREATE TABLE api_plan_adhesions (
    api_definition_id UUID NOT NULL REFERENCES api_definitions(id) ON DELETE CASCADE,
    environment_id    UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    adhered_by        UUID REFERENCES users(id) ON DELETE SET NULL,
    adhered_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (api_definition_id, environment_id)
);

------------------------------------------------------------------------
-- Access generations.

-- Advance the desired generation of these environments, in their id order
-- (one lock order for every writer).
CREATE FUNCTION plan_access_advance(envs UUID[]) RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE
    e UUID;
BEGIN
    FOR e IN SELECT DISTINCT x FROM unnest(envs) AS x WHERE x IS NOT NULL ORDER BY x LOOP
        INSERT INTO plan_access_generations AS g (environment_id, desired)
        SELECT id, 1 FROM environments WHERE id = e
        ON CONFLICT (environment_id) DO UPDATE SET desired = g.desired + 1, updated_at = NOW();
    END LOOP;
END
$$;

-- The environments where an API is deployed, or has subscriptions.
CREATE FUNCTION plan_api_environments(api UUID) RETURNS UUID[] LANGUAGE sql STABLE AS $$
    SELECT COALESCE(array_agg(DISTINCT e), '{}') FROM (
        SELECT environment_id AS e FROM api_deployments WHERE api_definition_id = api
        UNION SELECT environment_id FROM plan_subscriptions WHERE api_definition_id = api
    ) x
$$;

CREATE FUNCTION plan_subscriptions_advance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM plan_access_advance(ARRAY(SELECT DISTINCT environment_id FROM old_rows));
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM plan_access_advance(ARRAY(SELECT DISTINCT environment_id FROM new_rows));
    ELSE
        PERFORM plan_access_advance(ARRAY(
            SELECT environment_id FROM new_rows UNION SELECT environment_id FROM old_rows));
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER plan_subscriptions_advance_ins AFTER INSERT ON plan_subscriptions
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION plan_subscriptions_advance();
CREATE TRIGGER plan_subscriptions_advance_upd AFTER UPDATE ON plan_subscriptions
    REFERENCING NEW TABLE AS new_rows OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION plan_subscriptions_advance();
CREATE TRIGGER plan_subscriptions_advance_del AFTER DELETE ON plan_subscriptions
    REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION plan_subscriptions_advance();

CREATE FUNCTION plan_keys_advance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM plan_access_advance(ARRAY(
        SELECT s.environment_id FROM plan_subscriptions s WHERE s.id IN (SELECT subscription_id FROM changed)));
    RETURN NULL;
END
$$;
CREATE TRIGGER plan_keys_advance_del AFTER DELETE ON plan_keys
    REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION plan_keys_advance();

CREATE FUNCTION plan_window_changed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM plan_access_advance(ARRAY[NEW.id]);
    RETURN NULL;
END
$$;
CREATE TRIGGER plan_window_changed AFTER UPDATE OF plans_offline_window_seconds ON environments
    FOR EACH ROW WHEN (OLD.plans_offline_window_seconds IS DISTINCT FROM NEW.plans_offline_window_seconds)
    EXECUTE FUNCTION plan_window_changed();

CREATE TRIGGER plan_keys_advance_ins AFTER INSERT ON plan_keys
    REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION plan_keys_advance();
CREATE TRIGGER plan_keys_advance_upd AFTER UPDATE ON plan_keys
    REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION plan_keys_advance();

------------------------------------------------------------------------
-- Plans.

CREATE FUNCTION plans_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.api_definition_id IS DISTINCT FROM OLD.api_definition_id THEN
        RAISE EXCEPTION 'a plan belongs to its API for good' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plans_api_fixed';
    END IF;
    IF NEW.latest_revision IS DISTINCT FROM OLD.latest_revision AND
       (NEW.latest_revision IS NULL OR NEW.latest_revision <> COALESCE(OLD.latest_revision, 0) + 1
        OR NOT EXISTS (SELECT 1 FROM plan_revisions WHERE plan_id = NEW.id AND revision = NEW.latest_revision)) THEN
        RAISE EXCEPTION 'latest must point to the next stored revision'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_revisions_sequence';
    END IF;
    IF (OLD.published_once OR OLD.latest_revision IS NOT NULL) AND NEW.security IS DISTINCT FROM OLD.security THEN
        RAISE EXCEPTION 'the security of a published plan is fixed' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plans_security_fixed';
    END IF;
    IF NEW.published_once IS DISTINCT FROM OLD.published_once AND OLD.published_once THEN
        RAISE EXCEPTION 'published_once cannot be cleared' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plans_security_fixed';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NOT ((OLD.status, NEW.status) IN (
                ('staging', 'published'), ('staging', 'closed'),
                ('published', 'deprecated'), ('published', 'closed'),
                ('deprecated', 'closed'))) THEN
            RAISE EXCEPTION 'a plan cannot go from % to %', OLD.status, NEW.status
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plans_status_transition';
        END IF;
        IF NEW.status = 'deprecated' AND NEW.security = 'keyless' THEN
            RAISE EXCEPTION 'a keyless plan is closed, not deprecated'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plans_keyless_not_deprecated';
        END IF;
        IF NEW.status = 'published' THEN
            -- API deletion holds the matching exclusive transaction lock
            -- across preflight and cleanup. Never wait behind cleanup.
            IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('plans:' || NEW.api_definition_id::text, 0)) THEN
                RAISE EXCEPTION 'the API is being removed'
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'plans_api_deleting';
            END IF;
            NEW.published_once := TRUE;
        END IF;
        IF NEW.status = 'closed' THEN
            NEW.closed_at := NOW();
        END IF;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER plans_guard BEFORE UPDATE ON plans FOR EACH ROW EXECUTE FUNCTION plans_guard();

-- A published plan is created staging and published afterwards.
CREATE FUNCTION plans_insert_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'staging' OR NEW.published_once OR NEW.latest_revision IS NOT NULL THEN
        RAISE EXCEPTION 'a plan starts in staging, without revisions'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plans_status_transition';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER plans_insert_guard BEFORE INSERT ON plans FOR EACH ROW EXECUTE FUNCTION plans_insert_guard();

-- A plan that ever served goes only once closed; with its API too.
-- A staging plan never published, and without subscriptions, may go.
CREATE FUNCTION plans_delete_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.status = 'closed' OR (OLD.status = 'staging' AND NOT OLD.published_once) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'plan % is %: close it first', OLD.slug, OLD.status
        USING ERRCODE = 'restrict_violation', CONSTRAINT = 'plans_open';
END
$$;
CREATE TRIGGER plans_delete_guard BEFORE DELETE ON plans FOR EACH ROW EXECUTE FUNCTION plans_delete_guard();

-- Closing (or deprecating) a plan changes access everywhere it is used,
-- without a deployment: closing ends its subscriptions and revokes their keys.
CREATE FUNCTION plans_status_changed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM plan_access_advance(plan_api_environments(NEW.api_definition_id));
    IF NEW.status = 'closed' THEN
        UPDATE plan_subscriptions SET status = 'closed', closed_at = NOW(), close_reason = 'plan_closed',
            version = version + 1, updated_at = NOW()
        WHERE plan_id = NEW.id AND status IN ('pending', 'accepted', 'paused');
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER plans_status_changed AFTER UPDATE OF status ON plans FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION plans_status_changed();

CREATE FUNCTION plan_revisions_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        -- The author FK is ON DELETE SET NULL. Only the FK cleanup of
        -- a disappeared author is allowed, with exactly the same revision.
        IF OLD.created_by IS NOT NULL AND NEW.created_by IS NULL
           AND NOT EXISTS (SELECT 1 FROM users WHERE id = OLD.created_by)
           AND (NEW.plan_id, NEW.revision, NEW.security, NEW.body, NEW.body_hash, NEW.created_at)
               IS NOT DISTINCT FROM
               (OLD.plan_id, OLD.revision, OLD.security, OLD.body, OLD.body_hash, OLD.created_at) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a plan revision never changes' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plan_revisions_immutable';
    END IF;
    -- DELETE: only with its plan.
    IF EXISTS (SELECT 1 FROM plans WHERE id = OLD.plan_id) THEN
        RAISE EXCEPTION 'a plan revision goes only with its plan' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plan_revisions_immutable';
    END IF;
    RETURN OLD;
END
$$;
CREATE TRIGGER plan_revisions_guard BEFORE UPDATE OR DELETE ON plan_revisions
    FOR EACH ROW EXECUTE FUNCTION plan_revisions_guard();

-- A revision is the next of its plan, with the plan's security, and a
-- closed plan takes none.
CREATE FUNCTION plan_revisions_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    p plans%ROWTYPE;
BEGIN
    SELECT * INTO p FROM plans WHERE id = NEW.plan_id FOR UPDATE;
    IF p.status = 'closed' THEN
        RAISE EXCEPTION 'a closed plan takes no revision' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plans_status_transition';
    END IF;
    IF NEW.security IS DISTINCT FROM p.security THEN
        RAISE EXCEPTION 'a revision has the security of its plan' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plans_security_fixed';
    END IF;
    IF NEW.revision IS DISTINCT FROM COALESCE(p.latest_revision, 0) + 1 THEN
        RAISE EXCEPTION 'revision % is not the next of plan %', NEW.revision, p.slug
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_revisions_sequence';
    END IF;
    UPDATE plans SET latest_revision = NEW.revision, version = version + 1, updated_at = NOW()
    WHERE id = NEW.plan_id;
    RETURN NEW;
END
$$;
CREATE TRIGGER plan_revisions_insert AFTER INSERT ON plan_revisions
    FOR EACH ROW EXECUTE FUNCTION plan_revisions_insert();

------------------------------------------------------------------------
-- Subscriptions.

CREATE FUNCTION plan_subscriptions_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    p plans%ROWTYPE;
    app applications%ROWTYPE;
    owner_active BOOLEAN;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.api_definition_id, NEW.plan_id, NEW.application_id, NEW.environment_id)
                IS DISTINCT FROM (OLD.api_definition_id, OLD.plan_id, OLD.application_id, OLD.environment_id) THEN
            RAISE EXCEPTION 'a subscription keeps its plan, application and environment'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_fixed';
        END IF;
        IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
            IF OLD.status IN ('rejected', 'closed') AND
               (NEW.starts_at, NEW.ends_at) IS DISTINCT FROM (OLD.starts_at, OLD.ends_at) THEN
                RAISE EXCEPTION 'a closed subscription is closed for good'
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_status_transition';
            END IF;
            RETURN NEW;
        END IF;
        IF NOT ((OLD.status, NEW.status) IN (
                ('pending', 'accepted'), ('pending', 'rejected'), ('pending', 'closed'),
                ('accepted', 'paused'), ('accepted', 'closed'),
                ('paused', 'accepted'), ('paused', 'closed'))) THEN
            RAISE EXCEPTION 'a subscription cannot go from % to %', OLD.status, NEW.status
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_status_transition';
        END IF;
        IF NEW.status IN ('rejected', 'closed') THEN
            NEW.closed_at := NOW();
        END IF;
        -- Only granting needs the plan and the owner as they are now.
        IF NOT (NEW.status = 'accepted') THEN
            RETURN NEW;
        END IF;
    END IF;

    SELECT * INTO p FROM plans WHERE id = NEW.plan_id FOR SHARE;
    IF p.security = 'keyless' THEN
        RAISE EXCEPTION 'a keyless plan takes no subscription'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_keyless';
    END IF;
    -- New subscriptions, approvals and resumptions need a published plan;
    -- a deprecated plan keeps the subscriptions it has, and takes no more.
    IF TG_OP = 'INSERT' OR OLD.status = 'pending' THEN
        IF p.status <> 'published' THEN
            RAISE EXCEPTION 'plan % is %: it takes no new subscription', p.slug, p.status
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_plan_open';
        END IF;
    ELSIF p.status NOT IN ('published', 'deprecated') THEN
        RAISE EXCEPTION 'plan % is %', p.slug, p.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_plan_open';
    END IF;
    IF TG_OP = 'INSERT' AND NEW.status NOT IN ('pending', 'accepted') THEN
        RAISE EXCEPTION 'a subscription starts pending or accepted'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_status_transition';
    END IF;
    SELECT * INTO app FROM applications WHERE id = NEW.application_id FOR SHARE;
    SELECT u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL INTO owner_active FROM users u WHERE u.id = app.owner_id FOR SHARE;
    IF app.status <> 'active' OR NOT COALESCE(owner_active, FALSE) THEN
        RAISE EXCEPTION 'the application or its owner is not active'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_subscriptions_application_active';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER plan_subscriptions_guard BEFORE INSERT OR UPDATE ON plan_subscriptions
    FOR EACH ROW EXECUTE FUNCTION plan_subscriptions_guard();

-- Closing or rejecting a subscription revokes its keys.
CREATE FUNCTION plan_subscriptions_closed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'subscription_' || NEW.status
    WHERE subscription_id = NEW.id AND revoked_at IS NULL;
    RETURN NULL;
END
$$;
CREATE TRIGGER plan_subscriptions_closed AFTER UPDATE OF status ON plan_subscriptions FOR EACH ROW
    WHEN (NEW.status IN ('rejected', 'closed') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION plan_subscriptions_closed();

------------------------------------------------------------------------
-- Keys.

CREATE FUNCTION plan_keys_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    s plan_subscriptions%ROWTYPE;
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT * INTO s FROM plan_subscriptions WHERE id = NEW.subscription_id FOR UPDATE;
        IF s.status <> 'accepted' THEN
            RAISE EXCEPTION 'keys are issued to accepted subscriptions'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_keys_subscription_accepted';
        END IF;
        -- A suspended owner can still have an accepted subscription.
        -- Hold the active owner through commit so deactivation either
        -- precedes this check or sees the committed key to revoke it.
        PERFORM 1 FROM applications a JOIN users u ON u.id = a.owner_id
            WHERE a.id = s.application_id AND a.status = 'active'
              AND u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL
            FOR SHARE OF u;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'the owner must be active for issuance'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_keys_owner_active';
        END IF;
        IF NEW.revoked_at IS NOT NULL OR NEW.replaced_by IS NOT NULL THEN
            RAISE EXCEPTION 'a new key is valid' USING ERRCODE = 'check_violation',
                CONSTRAINT = 'plan_keys_fixed';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.subscription_id, NEW.verifier, NEW.hint, NEW.created_at, NEW.expires_at)
            IS DISTINCT FROM (OLD.subscription_id, OLD.verifier, OLD.hint, OLD.created_at, OLD.expires_at) THEN
        RAISE EXCEPTION 'a key never changes, only ends' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plan_keys_fixed';
    END IF;
    IF OLD.revoked_at IS NOT NULL AND
       (NEW.revoked_at, NEW.revoked_reason, NEW.grace_until, NEW.replaced_by)
            IS DISTINCT FROM (OLD.revoked_at, OLD.revoked_reason, OLD.grace_until, OLD.replaced_by) THEN
        RAISE EXCEPTION 'a revoked key is revoked for good' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'plan_keys_fixed';
    END IF;
    -- A grace only shortens, and a replacement is for good.
    IF OLD.replaced_by IS NOT NULL AND NEW.replaced_by IS DISTINCT FROM OLD.replaced_by THEN
        RAISE EXCEPTION 'a key is replaced once' USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_keys_fixed';
    END IF;
    IF OLD.grace_until IS NOT NULL AND (NEW.grace_until IS NULL OR NEW.grace_until > OLD.grace_until) THEN
        RAISE EXCEPTION 'a grace never grows' USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_keys_fixed';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER plan_keys_guard BEFORE INSERT OR UPDATE ON plan_keys
    FOR EACH ROW EXECUTE FUNCTION plan_keys_guard();

------------------------------------------------------------------------
-- Applications and their owners.

CREATE FUNCTION applications_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    owner_active BOOLEAN;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.owner_id IS DISTINCT FROM OLD.owner_id
       AND NOT (OLD.status = 'archived' AND NEW.owner_id IS NULL
                AND NOT EXISTS (SELECT 1 FROM users WHERE id = OLD.owner_id)) THEN
        RAISE EXCEPTION 'an application keeps its owner'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'applications_owner_fixed';
    END IF;
    IF TG_OP = 'INSERT' OR NEW.owner_id IS DISTINCT FROM OLD.owner_id THEN
        IF NEW.owner_id IS NOT NULL THEN
            SELECT u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL INTO owner_active FROM users u WHERE u.id = NEW.owner_id FOR SHARE;
            IF NOT COALESCE(owner_active, FALSE) THEN
                RAISE EXCEPTION 'the owner of an application is an active account'
                    USING ERRCODE = 'check_violation', CONSTRAINT = 'applications_owner_active';
            END IF;
        END IF;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'active' THEN
            RAISE EXCEPTION 'an application starts active' USING ERRCODE = 'check_violation',
                CONSTRAINT = 'applications_status_transition';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status = 'archived' AND NEW.status <> 'archived' THEN
        RAISE EXCEPTION 'an archived application is archived for good' USING ERRCODE = 'check_violation',
            CONSTRAINT = 'applications_status_transition';
    END IF;
    IF NEW.status = 'archived' AND OLD.status <> 'archived' THEN
        NEW.archived_at := NOW();
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER applications_guard BEFORE INSERT OR UPDATE ON applications
    FOR EACH ROW EXECUTE FUNCTION applications_guard();

CREATE FUNCTION applications_archived() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE plan_subscriptions SET status = 'closed', close_reason = 'application_archived',
        version = version + 1, updated_at = NOW()
    WHERE application_id = NEW.id AND status IN ('pending', 'accepted', 'paused');
    RETURN NULL;
END
$$;
CREATE TRIGGER applications_archived AFTER UPDATE OF status ON applications FOR EACH ROW
    WHEN (NEW.status = 'archived' AND OLD.status <> 'archived') EXECUTE FUNCTION applications_archived();

-- An owner disabled: every key of their applications is revoked, paused
-- subscriptions included; re-enabling the owner brings none back, a new key
-- must be issued. An owner retired or deleted: their applications are
-- archived, which closes the subscriptions and revokes the keys.
--
-- users.retired_at (000066) is read from the row, never named: this
-- trigger does not hold that column, which 000066's down migration drops.
CREATE FUNCTION plan_owner_changed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    retired BOOLEAN := FALSE;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        retired := (to_jsonb(NEW) ->> 'retired_at') IS NOT NULL AND (to_jsonb(OLD) ->> 'retired_at') IS NULL;
        IF NOT ((OLD.is_active AND NOT NEW.is_active) OR retired) THEN
            RETURN NEW;
        END IF;
    END IF;
    -- Every environment this can touch first, in order (one lock order).
    PERFORM plan_access_advance(ARRAY(
        SELECT s.environment_id FROM plan_subscriptions s JOIN applications a ON a.id = s.application_id
        WHERE a.owner_id = OLD.id));
    IF TG_OP = 'DELETE' OR retired THEN
        UPDATE applications SET status = 'archived', version = version + 1, updated_at = NOW()
        WHERE owner_id = OLD.id AND status = 'active';
    END IF;
    UPDATE plan_keys k SET revoked_at = NOW(), revoked_reason = 'owner_inactive'
    FROM plan_subscriptions s JOIN applications a ON a.id = s.application_id
    WHERE k.subscription_id = s.id AND a.owner_id = OLD.id AND k.revoked_at IS NULL;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER plan_owner_disabled AFTER UPDATE ON users FOR EACH ROW
    EXECUTE FUNCTION plan_owner_changed();
CREATE TRIGGER plan_owner_deleted BEFORE DELETE ON users FOR EACH ROW
    EXECUTE FUNCTION plan_owner_changed();

------------------------------------------------------------------------
-- Adhesion.

CREATE FUNCTION api_deployments_keep_plans_mode() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Take the same transaction lock in either insertion order.
    PERFORM pg_advisory_xact_lock(hashtextextended('adhesion:' || NEW.api_definition_id::text ||
        ':' || NEW.environment_id::text, 0));
    IF TG_TABLE_NAME = 'api_plan_adhesions' THEN
        IF EXISTS (SELECT 1 FROM api_deployments WHERE api_definition_id = NEW.api_definition_id
                AND environment_id = NEW.environment_id AND auth_mode = 'legacy') THEN
            RAISE EXCEPTION 'switch the deployment before recording adhesion'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'api_deployments_plans_adhered';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.auth_mode = 'legacy' AND EXISTS (SELECT 1 FROM api_plan_adhesions
            WHERE api_definition_id = NEW.api_definition_id AND environment_id = NEW.environment_id) THEN
        RAISE EXCEPTION 'this API adhered to plans in this environment: it is deployed in plans mode'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'api_deployments_plans_adhered';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER api_adhesions_keep_plans_mode BEFORE INSERT OR UPDATE ON api_plan_adhesions
    FOR EACH ROW EXECUTE FUNCTION api_deployments_keep_plans_mode();
CREATE TRIGGER api_deployments_keep_plans_mode BEFORE INSERT OR UPDATE ON api_deployments
    FOR EACH ROW EXECUTE FUNCTION api_deployments_keep_plans_mode();

-- Permissions: editing plans, managing applications, deciding subscriptions
-- (plan_subscriptions:write) and issuing or revoking keys (plan_keys:write)
-- are distinct grants. Editors edit plans and applications; deciding and
-- keys stay with admins unless a role is given them.
-- Remember exactly what this migration added, for a lossless downgrade.
CREATE TABLE plan_seed_grants (
    role_id UUID PRIMARY KEY REFERENCES roles(id) ON DELETE CASCADE,
    added TEXT[] NOT NULL
);
INSERT INTO plan_seed_grants(role_id, added)
SELECT r.id, ARRAY(
    SELECT g FROM unnest(ARRAY['plans:read', 'applications:read', 'plan_subscriptions:read']
       || CASE WHEN r.name = 'editor' THEN ARRAY['plans:write', 'applications:write'] ELSE ARRAY[]::text[] END) g
    WHERE NOT r.permissions ? g)
FROM roles r WHERE r.is_system AND r.name IN ('editor', 'viewer');

UPDATE roles r SET permissions = r.permissions || to_jsonb(g.added)
FROM plan_seed_grants g WHERE g.role_id = r.id AND cardinality(g.added) > 0;
