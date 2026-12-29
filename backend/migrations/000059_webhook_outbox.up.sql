-- The webhook delivery log becomes the Event Gateway's outbox: a message's
-- deliveries are written, with the body to send, before the message is
-- acknowledged, and senders on every replica take them from here.

-- An ordered subscription sends one message at a time per message key.
ALTER TABLE webhook_subscriptions ADD COLUMN ordered BOOLEAN NOT NULL DEFAULT false;
-- max_attempts counts every attempt: four use each of the three waits.
-- Existing subscriptions keep their policy.
ALTER TABLE webhook_subscriptions
    ALTER COLUMN retry_policy SET DEFAULT '{"max_attempts":4,"backoff_seconds":[10,30,90]}';

ALTER TABLE webhook_deliveries
    -- the order deliveries were written in
    ADD COLUMN seq BIGSERIAL,
    -- the body to send; dropped once delivered
    ADD COLUMN payload BYTEA,
    -- the message key, the lane of an ordered subscription
    ADD COLUMN ordering_key BYTEA,
    -- The ordered delivery already being sent, including its retry waits.
    ADD COLUMN holds_lane BOOLEAN NOT NULL DEFAULT false,
    -- why the gateway ended a delivery without sending it
    ADD COLUMN reason TEXT;

-- The older Event Gateway kept no body, and retried in memory: what it
-- left pending cannot be sent, and what failed cannot be retried.
UPDATE webhook_deliveries
SET status = 'failed', reason = 'no_payload', next_retry_at = NULL, completed_at = now()
WHERE status = 'pending';
UPDATE webhook_deliveries SET reason = 'no_payload' WHERE status = 'failed';

DROP INDEX IF EXISTS idx_webhook_deliveries_pending;
-- the deliveries due, oldest first
CREATE INDEX idx_webhook_deliveries_due
    ON webhook_deliveries (next_retry_at, seq) WHERE status = 'pending';
-- the head of each lane. The message key has no size limit, more than an
-- index entry takes: the index holds its SHA-256, and the claim compares
-- the keys themselves too.
CREATE INDEX idx_webhook_deliveries_lane
    ON webhook_deliveries (subscription_id, sha256(coalesce(ordering_key, ''::bytea)), seq)
    WHERE status = 'pending';
-- A manual retry can put an older row back in front of a claimed one.
-- Enforce one holder even if two senders see different pending rows.
CREATE UNIQUE INDEX idx_webhook_deliveries_holder
    ON webhook_deliveries (subscription_id, sha256(coalesce(ordering_key, ''::bytea)))
    WHERE holds_lane;
-- the finished deliveries past their retention
CREATE INDEX idx_webhook_deliveries_completed
    ON webhook_deliveries (completed_at) WHERE status <> 'pending';
