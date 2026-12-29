-- The plans an API offers on the developer portal, in the order shown.
CREATE TABLE api_plans (
    api_definition_id UUID NOT NULL REFERENCES api_definitions(id) ON DELETE CASCADE,
    plan_id           TEXT NOT NULL CHECK (plan_id <> ''),
    position          INT  NOT NULL DEFAULT 0,
    PRIMARY KEY (api_definition_id, plan_id)
);

-- Where a subscription was asked for. A console one names a consumer the
-- operator manages. A portal one has its own consumer, dev-<subscription
-- id>, bound to the API's service in each environment the API is published
-- to, with the key its developer issued.
ALTER TABLE subscriptions
    ADD COLUMN origin TEXT NOT NULL DEFAULT 'console'
    CHECK (origin IN ('console', 'portal'));

-- One open portal subscription per developer and API (the console's are
-- one per consumer and API, idx_subscriptions_unique).
CREATE UNIQUE INDEX idx_subscriptions_portal_unique
    ON subscriptions (requested_by, api_definition_id)
    WHERE origin = 'portal' AND status IN ('pending', 'active');

-- portal_credentials: the key of a portal subscription and whether its
-- consumers are to reconcile.
--
-- key_sealed: the key, sealed by the backend; NULL while none was issued,
--   and once the subscription is revoked.
-- dirty/version: the consumers are to reconcile. Marked in the same
--   transaction as the change that calls for it; a reconciliation clears
--   it only if no change came meanwhile (version unchanged).
--
-- Rows outlive their subscription (no foreign key): its consumers are
-- removed after it is gone, then the row.
CREATE TABLE portal_credentials (
    subscription_id   UUID PRIMARY KEY,
    consumer_username TEXT NOT NULL UNIQUE,
    key_sealed        TEXT,
    key_issued_at     TIMESTAMPTZ,
    dirty             BOOLEAN NOT NULL DEFAULT FALSE,
    version           BIGINT  NOT NULL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_portal_credentials_due ON portal_credentials(updated_at) WHERE dirty;

CREATE FUNCTION mark_portal_credential(p_subscription UUID) RETURNS void AS $$
BEGIN
    UPDATE portal_credentials
    SET dirty = TRUE, version = version + 1, updated_at = NOW()
    WHERE subscription_id = p_subscription;
END
$$ LANGUAGE plpgsql;

CREATE FUNCTION subscriptions_portal_credentials() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO portal_credentials (subscription_id, consumer_username)
        VALUES (NEW.id, NEW.consumer_username);
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM mark_portal_credential(OLD.id);
        RETURN OLD;
    END IF;
    -- a revoked subscription's key is gone with it, in the same transaction
    IF NEW.status = 'revoked' THEN
        UPDATE portal_credentials SET key_sealed = NULL, key_issued_at = NULL
        WHERE subscription_id = NEW.id;
    END IF;
    PERFORM mark_portal_credential(NEW.id);
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER subscriptions_portal_created
    AFTER INSERT ON subscriptions FOR EACH ROW
    WHEN (NEW.origin = 'portal')
    EXECUTE FUNCTION subscriptions_portal_credentials();

CREATE TRIGGER subscriptions_portal_changed
    AFTER UPDATE ON subscriptions FOR EACH ROW
    WHEN (NEW.origin = 'portal' AND (OLD.status IS DISTINCT FROM NEW.status
       OR OLD.plan_id IS DISTINCT FROM NEW.plan_id))
    EXECUTE FUNCTION subscriptions_portal_credentials();

CREATE TRIGGER subscriptions_portal_deleted
    BEFORE DELETE ON subscriptions FOR EACH ROW
    WHEN (OLD.origin = 'portal')
    EXECUTE FUNCTION subscriptions_portal_credentials();

-- A deployment added, moved or removed changes where an API's portal
-- subscriptions have their consumer, and the service it is bound to.
CREATE FUNCTION api_deployments_mark_portal_credentials() RETURNS trigger AS $$
DECLARE
    apis UUID[];
BEGIN
    IF TG_OP = 'INSERT' THEN
        apis := ARRAY[NEW.api_definition_id];
    ELSIF TG_OP = 'DELETE' THEN
        apis := ARRAY[OLD.api_definition_id];
    ELSE
        apis := ARRAY[NEW.api_definition_id, OLD.api_definition_id];
    END IF;
    UPDATE portal_credentials c
    SET dirty = TRUE, version = c.version + 1, updated_at = NOW()
    FROM subscriptions s
    WHERE s.id = c.subscription_id AND s.api_definition_id = ANY(apis);
    RETURN NULL;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER api_deployments_portal_added
    AFTER INSERT OR DELETE ON api_deployments FOR EACH ROW
    EXECUTE FUNCTION api_deployments_mark_portal_credentials();

CREATE TRIGGER api_deployments_portal_moved
    AFTER UPDATE ON api_deployments FOR EACH ROW
    WHEN (OLD.environment_id IS DISTINCT FROM NEW.environment_id
       OR OLD.api_definition_id IS DISTINCT FROM NEW.api_definition_id
       OR OLD.service_id IS DISTINCT FROM NEW.service_id)
    EXECUTE FUNCTION api_deployments_mark_portal_credentials();

-- Subscriptions the portal asked for until now named dev-<username>, a
-- consumer nothing created: they become portal subscriptions, each with
-- its own consumer and no key yet.
UPDATE subscriptions s
SET origin = 'portal', consumer_username = 'dev-' || s.id::text,
    status = CASE WHEN NOT u.is_active AND s.status = 'active'
                  THEN 'suspended' ELSE s.status END
FROM users u JOIN roles r ON r.id = u.role_id
WHERE u.id = s.requested_by AND r.name = 'developer';

INSERT INTO portal_credentials (subscription_id, consumer_username)
SELECT id, consumer_username FROM subscriptions WHERE origin = 'portal';

-- Queue removal with the account change. Do this before a deletion clears
-- requested_by. A failed user change also rolls back the subscription changes.
CREATE FUNCTION retire_portal_keys() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        UPDATE subscriptions SET status = 'revoked', revoked_at = NOW(), updated_at = NOW()
        WHERE requested_by = OLD.id AND origin = 'portal' AND status <> 'revoked';
        RETURN OLD;
    END IF;

    UPDATE subscriptions SET status = 'suspended', updated_at = NOW()
    WHERE requested_by = OLD.id AND origin = 'portal' AND status = 'active';

    -- Include manually suspended subscriptions. Re-enabling a person must
    -- never bring back any of their former keys.
    UPDATE portal_credentials c SET key_sealed = NULL, key_issued_at = NULL,
        dirty = TRUE, version = c.version + 1, updated_at = NOW()
    FROM subscriptions s
    WHERE s.id = c.subscription_id AND s.requested_by = OLD.id
      AND s.origin = 'portal' AND c.key_sealed IS NOT NULL;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER portal_owner_disabled
    AFTER UPDATE OF is_active ON users FOR EACH ROW
    WHEN (OLD.is_active AND NOT NEW.is_active)
    EXECUTE FUNCTION retire_portal_keys();

CREATE TRIGGER portal_owner_deleted
    BEFORE DELETE ON users FOR EACH ROW
    EXECUTE FUNCTION retire_portal_keys();
