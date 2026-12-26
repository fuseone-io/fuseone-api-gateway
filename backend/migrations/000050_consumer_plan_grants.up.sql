-- The consumer groups subscriptions manage: in an environment, the
-- consumer's group is the plan's because a subscription set it. A group
-- set by hand has no row and is never taken away. pending: a write was
-- intended or failed, and the next reconciliation of the consumer there
-- settles it against the gateway. Rows outlive subscriptions (and their
-- API's deletion): what a subscription gave is taken away after it is gone.
CREATE TABLE consumer_plan_grants (
    environment_id    UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    consumer_username TEXT NOT NULL,
    plan_id           TEXT NOT NULL,
    pending           BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (environment_id, consumer_username)
);

CREATE INDEX idx_consumer_plan_grants_pending ON consumer_plan_grants(environment_id) WHERE pending;
CREATE INDEX idx_consumer_plan_grants_consumer ON consumer_plan_grants(consumer_username);

-- Until now a plan was set in the default environment, and taken away there
-- when the consumer's last active subscription to it was revoked: the same
-- groups, managed. Nothing is pending: they are reconciled when one of the
-- consumer's subscriptions changes.
INSERT INTO consumer_plan_grants (environment_id, consumer_username, plan_id)
SELECT DISTINCT ON (s.consumer_username) e.id, s.consumer_username, s.plan_id
FROM subscriptions s CROSS JOIN environments e
WHERE e.is_default
  AND s.plan_id <> ''
  AND s.status IN ('active', 'suspended')
ORDER BY s.consumer_username, (s.status = 'active') DESC, s.approved_at DESC NULLS LAST;
