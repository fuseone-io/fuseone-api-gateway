// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The delivery log is also the webhooks' outbox: each message becomes one
// pending delivery per subscription, with the body to send, before its
// position is committed. Senders claim due deliveries, and a delivery
// stays pending, holding its lane on ordered subscriptions, until it
// succeeds, fails for good or is skipped.

// NewDelivery is a message to send to one subscription.
type NewDelivery struct {
	SubscriptionID uuid.UUID
	EventApiID     uuid.UUID
	Partition      int32
	Offset         int64
	// OrderingKey is the message key: an ordered subscription sends one
	// message at a time per key, and per subscription without one (nil).
	OrderingKey []byte
	Payload     []byte
}

// OutboxDelivery is a claimed delivery.
type OutboxDelivery struct {
	ID             uuid.UUID
	SubscriptionID uuid.UUID
	EventApiID     uuid.UUID
	// Attempts made before this one.
	Attempts int
	Payload  []byte
	// LeaseUntil is the end of the claim's lease, as stored: reports
	// match it.
	LeaseUntil time.Time
}

// Enqueue records a message's deliveries in one transaction, due now.
func (r *WebhookRepository) Enqueue(ctx context.Context, deliveries []NewDelivery) error {
	if len(deliveries) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, d := range deliveries {
			batch.Queue(`INSERT INTO webhook_deliveries
				(subscription_id, event_api_id, kafka_partition, kafka_offset, status, attempts,
				 next_retry_at, payload, ordering_key)
				VALUES ($1, $2, $3, $4, 'pending', 0, now(), $5, $6)`,
				d.SubscriptionID, d.EventApiID, d.Partition, d.Offset, d.Payload, d.OrderingKey)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

// ClaimDue takes up to limit pending deliveries that are due, and holds
// them for lease: a sender that stops before marking one leaves it due
// again after the lease. An ordered delivery holds its lane through
// automatic retries and lease changes. A manual retry may restore an
// older pending row, but it cannot preempt the current holder.
func (r *WebhookRepository) ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]OutboxDelivery, error) {
	rows, err := r.pool.Query(ctx, `
		UPDATE webhook_deliveries d
		SET next_retry_at = now() + make_interval(secs => $2), holds_lane = picked.ordered
		FROM (
			SELECT c.id, s.ordered FROM webhook_deliveries c
			JOIN webhook_subscriptions s ON s.id = c.subscription_id
			WHERE c.status = 'pending' AND c.next_retry_at <= now()
			  AND (NOT s.ordered OR c.holds_lane OR (
				NOT EXISTS (
					SELECT 1 FROM webhook_deliveries h
					WHERE h.subscription_id = c.subscription_id AND h.holds_lane
					  AND sha256(coalesce(h.ordering_key, ''::bytea)) = sha256(coalesce(c.ordering_key, ''::bytea)))
				AND NOT EXISTS (
					SELECT 1 FROM webhook_deliveries e
					WHERE e.subscription_id = c.subscription_id AND e.status = 'pending'
					  AND sha256(coalesce(e.ordering_key, ''::bytea)) = sha256(coalesce(c.ordering_key, ''::bytea))
					  AND e.ordering_key IS NOT DISTINCT FROM c.ordering_key AND e.seq < c.seq)))
			ORDER BY c.next_retry_at, c.seq
			LIMIT $1
			FOR UPDATE OF c SKIP LOCKED) picked
		WHERE d.id = picked.id
		RETURNING d.id, d.subscription_id, d.event_api_id, d.attempts, d.payload, d.next_retry_at`,
		limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxDelivery
	for rows.Next() {
		var d OutboxDelivery
		if err := rows.Scan(&d.ID, &d.SubscriptionID, &d.EventApiID, &d.Attempts, &d.Payload, &d.LeaseUntil); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		// A concurrent claim saw a different head while a manual retry
		// committed. The unique index rolled back the entire statement.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "idx_webhook_deliveries_holder" {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

func statusOrNull(code int) *int {
	if code == 0 {
		return nil
	}
	return &code
}

// ErrLeaseLost: the delivery is no longer the sender's to report. Each
// claim sets next_retry_at to its own lease's end, and a delivery is only
// claimed again once that lease ended, so a report matching it comes from
// the last claim. A late sender whose delivery nobody took still reports.
var ErrLeaseLost = errors.New("webhook delivery lease lost")

func checkClaim(tag pgconn.CommandTag, err error) error {
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// MarkDelivered records a successful attempt. The body is dropped: a
// delivered message is not sent again.
func (r *WebhookRepository) MarkDelivered(ctx context.Context, d OutboxDelivery, statusCode int) error {
	return checkClaim(r.pool.Exec(ctx, `UPDATE webhook_deliveries
		SET status = 'success', attempts = attempts + 1, last_status_code = $2, last_error = NULL,
		    next_retry_at = NULL, completed_at = now(), payload = NULL, holds_lane = false
		WHERE id = $1 AND status = 'pending' AND next_retry_at = $3
			AND attempts = $4`, d.ID, statusOrNull(statusCode), d.LeaseUntil, d.Attempts))
}

// MarkRetry records a failed attempt and when to try again.
func (r *WebhookRepository) MarkRetry(ctx context.Context, d OutboxDelivery, statusCode int, errMsg string, at time.Time) error {
	return checkClaim(r.pool.Exec(ctx, `UPDATE webhook_deliveries
		SET attempts = attempts + 1, last_status_code = $2, last_error = $3, next_retry_at = $4
		WHERE id = $1 AND status = 'pending' AND next_retry_at = $5
			AND attempts = $6`, d.ID, statusOrNull(statusCode), errMsg, at, d.LeaseUntil, d.Attempts))
}

// MarkFailed records the last failed attempt. The body stays for a
// manual retry.
func (r *WebhookRepository) MarkFailed(ctx context.Context, d OutboxDelivery, statusCode int, errMsg string) error {
	return checkClaim(r.pool.Exec(ctx, `UPDATE webhook_deliveries
		SET status = 'failed', attempts = attempts + 1, last_status_code = $2, last_error = $3,
		    next_retry_at = NULL, completed_at = now(), holds_lane = false
		WHERE id = $1 AND status = 'pending' AND next_retry_at = $4
			AND attempts = $5`, d.ID, statusOrNull(statusCode), errMsg, d.LeaseUntil, d.Attempts))
}

// MarkSkipped records a delivery that was not attempted, and why. The
// body stays for a manual retry.
func (r *WebhookRepository) MarkSkipped(ctx context.Context, d OutboxDelivery, reason string) error {
	return checkClaim(r.pool.Exec(ctx, `UPDATE webhook_deliveries
		SET status = 'skipped', reason = $2, next_retry_at = NULL, completed_at = now(), holds_lane = false
		WHERE id = $1 AND status = 'pending' AND next_retry_at = $3
			AND attempts = $4`, d.ID, reason, d.LeaseUntil, d.Attempts))
}

// RecordFailure counts a delivery that failed for good. At the
// subscription's threshold the circuit opens, or opens again after a
// failed probe, for a new cooldown.
func (r *WebhookRepository) RecordFailure(ctx context.Context, subID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `UPDATE webhook_subscriptions SET
		consecutive_failures = consecutive_failures + 1,
		circuit_status = CASE WHEN consecutive_failures + 1 >= COALESCE(NULLIF(circuit_breaker_threshold, 0), 5)
			THEN 'open' ELSE circuit_status END,
		circuit_opened_at = CASE WHEN consecutive_failures + 1 >= COALESCE(NULLIF(circuit_breaker_threshold, 0), 5)
			THEN now() ELSE circuit_opened_at END
		WHERE id = $1`, subID)
	return err
}

// RecordSuccess closes the circuit.
func (r *WebhookRepository) RecordSuccess(ctx context.Context, subID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `UPDATE webhook_subscriptions
		SET consecutive_failures = 0, circuit_status = 'closed', circuit_opened_at = NULL
		WHERE id = $1 AND (consecutive_failures <> 0 OR circuit_status <> 'closed')`, subID)
	return err
}

// TryProbe lets one delivery through a circuit that is open, or half-open
// with no answer from its probe, once the cooldown is over. The circuit
// becomes half-open with a new cooldown, so a probe that never reports
// is replaced after it. It reports whether this caller got the probe.
func (r *WebhookRepository) TryProbe(ctx context.Context, subID uuid.UUID, cooldown time.Duration) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE webhook_subscriptions
		SET circuit_status = 'half-open', circuit_opened_at = now()
		WHERE id = $1 AND circuit_status IN ('open', 'half-open')
		  AND (circuit_opened_at IS NULL OR circuit_opened_at <= now() - make_interval(secs => $2))`,
		subID, cooldown.Seconds())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// PurgeCompleted deletes up to limit deliveries that ended before before.
// Pending deliveries stay.
func (r *WebhookRepository) PurgeCompleted(ctx context.Context, before time.Time, limit int) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM webhook_deliveries WHERE id IN (
		SELECT id FROM webhook_deliveries
		WHERE status <> 'pending' AND completed_at < $1
		ORDER BY completed_at
		LIMIT $2 FOR UPDATE SKIP LOCKED)`, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
