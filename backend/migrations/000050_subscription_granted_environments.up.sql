-- The environments where a subscription's plan was given to its consumer:
-- released there too when it ends, even after the API was deployed
-- elsewhere.
ALTER TABLE subscriptions
    ADD COLUMN granted_environments UUID[] NOT NULL DEFAULT '{}';

-- Until now every plan was given in the default environment.
UPDATE subscriptions
SET granted_environments = ARRAY[e.id]
FROM environments e
WHERE e.is_default
  AND subscriptions.plan_id <> ''
  AND subscriptions.status IN ('active', 'suspended');
