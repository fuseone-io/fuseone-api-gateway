DROP INDEX IF EXISTS idx_webhook_deliveries_completed;
DROP INDEX IF EXISTS idx_webhook_deliveries_holder;
DROP INDEX IF EXISTS idx_webhook_deliveries_lane;
DROP INDEX IF EXISTS idx_webhook_deliveries_due;
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_pending
    ON webhook_deliveries (next_retry_at) WHERE status = 'pending';

ALTER TABLE webhook_deliveries
    DROP COLUMN reason,
    DROP COLUMN holds_lane,
    DROP COLUMN ordering_key,
    DROP COLUMN payload,
    DROP COLUMN seq;

ALTER TABLE webhook_subscriptions
    ALTER COLUMN retry_policy SET DEFAULT '{"max_attempts":3,"backoff_seconds":[10,30,90]}';
ALTER TABLE webhook_subscriptions DROP COLUMN ordered;
