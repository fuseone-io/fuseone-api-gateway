-- A subscription's grants: the environments where it gave its plan to its
-- consumer (it set the group, or holds it with another active subscription
-- to the plan). A plan is released only where a grant says it was given;
-- a grant of a subscription no longer active is a release still to make.
CREATE TABLE subscription_grants (
    subscription_id UUID NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
    environment_id  UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    granted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (subscription_id, environment_id)
);

CREATE INDEX idx_subscription_grants_environment ON subscription_grants(environment_id);

-- Until now a plan was set in the default environment, and taken away there
-- when no other active subscription to it was left: the same release, now
-- only where the consumer's group is still the plan's.
INSERT INTO subscription_grants (subscription_id, environment_id)
SELECT s.id, e.id
FROM subscriptions s CROSS JOIN environments e
WHERE e.is_default
  AND s.plan_id <> ''
  AND s.status IN ('active', 'suspended');
