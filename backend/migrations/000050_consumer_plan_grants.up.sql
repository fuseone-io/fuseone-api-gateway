-- The consumer groups subscriptions manage, per environment and consumer.
--
-- confirmed_plan: the group a subscription set there, confirmed written and
--   still in place; NULL when none is managed (a group set by hand is never
--   taken away nor overwritten).
-- intent_plan: a write whose outcome is unknown (an answer lost), and the
--   group it sets ('' removes it); NULL when none. The next reconciliation
--   settles it against the gateway.
-- dirty/version: the consumer's group there is to reconcile. Marked in the
--   same transaction as the change that calls for it; a reconciliation
--   clears it only if no change came meanwhile (version unchanged).
--
-- Rows outlive subscriptions (and their API's deletion): what they gave is
-- taken away after they are gone.
CREATE TABLE consumer_plan_grants (
    environment_id    UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    consumer_username TEXT NOT NULL,
    confirmed_plan    TEXT,
    intent_plan       TEXT,
    dirty             BOOLEAN NOT NULL DEFAULT FALSE,
    version           BIGINT NOT NULL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (environment_id, consumer_username)
);

CREATE INDEX idx_consumer_plan_grants_due ON consumer_plan_grants(updated_at)
    WHERE dirty OR intent_plan IS NOT NULL;
CREATE INDEX idx_consumer_plan_grants_consumer ON consumer_plan_grants(consumer_username);

-- mark_consumer_plans_dirty: the consumer's group is to reconcile where it
-- has a managed one, and where a subscription to api gives its plan (the
-- API's environments, the default one while it is deployed nowhere).
CREATE FUNCTION mark_consumer_plans_dirty(p_consumer TEXT, p_api UUID) RETURNS void AS $$
BEGIN
    INSERT INTO consumer_plan_grants AS g (environment_id, consumer_username, dirty, version)
    SELECT t.env, p_consumer, TRUE, 1 FROM (
        SELECT environment_id AS env FROM consumer_plan_grants WHERE consumer_username = p_consumer
        UNION
        SELECT environment_id FROM api_deployments WHERE api_definition_id = p_api
        UNION
        SELECT id FROM environments
        WHERE is_default AND NOT EXISTS (SELECT 1 FROM api_deployments WHERE api_definition_id = p_api)
    ) t
    ON CONFLICT (environment_id, consumer_username)
    DO UPDATE SET dirty = TRUE, version = g.version + 1, updated_at = NOW();
END
$$ LANGUAGE plpgsql;

CREATE FUNCTION subscriptions_mark_plans() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.plan_id <> '' THEN
            PERFORM mark_consumer_plans_dirty(OLD.consumer_username, OLD.api_definition_id);
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.plan_id <> '' THEN
        PERFORM mark_consumer_plans_dirty(OLD.consumer_username, OLD.api_definition_id);
    END IF;
    IF NEW.plan_id <> '' THEN
        PERFORM mark_consumer_plans_dirty(NEW.consumer_username, NEW.api_definition_id);
    END IF;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

-- a status change (or a deletion, an API's included) marks what it calls
-- for in its own transaction: a reconciliation cut short leaves it to the
-- worker
CREATE TRIGGER subscriptions_plan_changed
    AFTER UPDATE ON subscriptions FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status
       OR OLD.plan_id IS DISTINCT FROM NEW.plan_id
       OR OLD.consumer_username IS DISTINCT FROM NEW.consumer_username)
    EXECUTE FUNCTION subscriptions_mark_plans();

CREATE TRIGGER subscriptions_plan_deleted
    BEFORE DELETE ON subscriptions FOR EACH ROW
    EXECUTE FUNCTION subscriptions_mark_plans();

-- Until now a plan was set in the default environment, and taken away there
-- when the consumer's last active subscription to it was revoked: the same
-- groups, managed, reconciled when one of the consumer's subscriptions
-- changes.
INSERT INTO consumer_plan_grants (environment_id, consumer_username, confirmed_plan)
SELECT DISTINCT ON (s.consumer_username) e.id, s.consumer_username, s.plan_id
FROM subscriptions s CROSS JOIN environments e
WHERE e.is_default
  AND s.plan_id <> ''
  AND s.status IN ('active', 'suspended')
ORDER BY s.consumer_username, (s.status = 'active') DESC, s.approved_at DESC NULLS LAST;
