// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// WebhookRepository handles database operations for webhook_subscriptions and webhook_deliveries.
type WebhookRepository struct {
	pool   *pgxpool.Pool
	sealer *sealing.Sealer
}

func NewWebhookRepository(pool *pgxpool.Pool) *WebhookRepository {
	return &WebhookRepository{pool: pool}
}

const webhookCols = `id, event_api_id, url, secret, description, headers, retry_policy,
	is_active, ordered, filter_expression, circuit_breaker_threshold, circuit_status,
	circuit_opened_at, consecutive_failures, created_at, updated_at`

func scanWebhook(scan func(dest ...any) error) (model.WebhookSubscription, error) {
	var s model.WebhookSubscription
	err := scan(
		&s.ID, &s.EventApiID, &s.URL, &s.Secret, &s.Description,
		&s.Headers, &s.RetryPolicy,
		&s.IsActive, &s.Ordered, &s.FilterExpression, &s.CircuitBreakerThreshold, &s.CircuitStatus,
		&s.CircuitOpenedAt, &s.ConsecutiveFailures, &s.CreatedAt, &s.UpdatedAt,
	)
	s.SecretSet = s.Secret != ""
	return s, err
}

func (r *WebhookRepository) List(ctx context.Context, eventApiID uuid.UUID) ([]model.WebhookSubscription, error) {
	query := `SELECT ` + webhookCols + ` FROM webhook_subscriptions
		WHERE event_api_id = $1 ORDER BY created_at DESC`
	rows, err := r.pool.Query(ctx, query, eventApiID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []model.WebhookSubscription
	for rows.Next() {
		s, err := scanWebhook(rows.Scan)
		if err != nil {
			return nil, err
		}
		items = append(items, s)
	}
	return items, nil
}

// GetByID returns the Event API's subscription, or nil when it has none
// with that id.
func (r *WebhookRepository) GetByID(ctx context.Context, eventApiID, id uuid.UUID) (*model.WebhookSubscription, error) {
	query := `SELECT ` + webhookCols + ` FROM webhook_subscriptions WHERE id = $1 AND event_api_id = $2`
	s, err := scanWebhook(func(dest ...any) error {
		return r.pool.QueryRow(ctx, query, id, eventApiID).Scan(dest...)
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

func (r *WebhookRepository) Create(ctx context.Context, s *model.WebhookSubscription) error {
	headers := s.Headers
	if headers == nil {
		headers = json.RawMessage(`{}`)
	}
	policy := s.RetryPolicy
	if policy == nil {
		policy = json.RawMessage(model.DefaultWebhookRetryPolicy)
	}
	query := `INSERT INTO webhook_subscriptions
		(event_api_id, url, secret, description, headers, retry_policy, is_active, ordered,
		 filter_expression, circuit_breaker_threshold)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, retry_policy, circuit_status, consecutive_failures, created_at, updated_at`
	secret, err := sealValue(r.sealer, s.Secret)
	if err != nil {
		return err
	}
	s.SecretSet = s.Secret != ""
	return r.pool.QueryRow(ctx, query,
		s.EventApiID, s.URL, secret, s.Description, headers, policy, s.IsActive, s.Ordered,
		s.FilterExpression, s.CircuitBreakerThreshold,
	).Scan(&s.ID, &s.RetryPolicy, &s.CircuitStatus, &s.ConsecutiveFailures, &s.CreatedAt, &s.UpdatedAt)
}

func (r *WebhookRepository) Update(ctx context.Context, s *model.WebhookSubscription) error {
	query := `UPDATE webhook_subscriptions
		SET url=$1, secret=$2, description=$3, headers=$4, retry_policy=$5, is_active=$6,
		    ordered=$7, filter_expression=$8, circuit_breaker_threshold=$9, updated_at=NOW()
		WHERE id=$10
		RETURNING updated_at`
	secret, err := sealValue(r.sealer, s.Secret)
	if err != nil {
		return err
	}
	s.SecretSet = s.Secret != ""
	return r.pool.QueryRow(ctx, query,
		s.URL, secret, s.Description, s.Headers, s.RetryPolicy, s.IsActive,
		s.Ordered, s.FilterExpression, s.CircuitBreakerThreshold, s.ID,
	).Scan(&s.UpdatedAt)
}

func (r *WebhookRepository) Delete(ctx context.Context, eventApiID, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM webhook_subscriptions WHERE id = $1 AND event_api_id = $2`, id, eventApiID)
	return err
}

func (r *WebhookRepository) ResetCircuitBreaker(ctx context.Context, eventApiID, id uuid.UUID) error {
	query := `UPDATE webhook_subscriptions
		SET circuit_status = 'closed', consecutive_failures = 0, circuit_opened_at = NULL
		WHERE id = $1 AND event_api_id = $2`
	_, err := r.pool.Exec(ctx, query, id, eventApiID)
	return err
}

var (
	// ErrDeliveryNotFound: the subscription has no such delivery.
	ErrDeliveryNotFound = errors.New("delivery not found")
	// ErrDeliveryNotRetryable: the delivery is pending or delivered, or
	// has no body to send.
	ErrDeliveryNotRetryable = errors.New("only a failed or skipped delivery with its message can be retried")
)

// RetryDelivery makes a failed or skipped delivery pending again, due now,
// with its policy's attempts anew.
func (r *WebhookRepository) RetryDelivery(ctx context.Context, subscriptionID, deliveryID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `UPDATE webhook_deliveries
		SET status = 'pending', attempts = 0, reason = NULL, next_retry_at = now(), completed_at = NULL
		WHERE id = $1 AND subscription_id = $2 AND status IN ('failed', 'skipped') AND payload IS NOT NULL`,
		deliveryID, subscriptionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM webhook_deliveries WHERE id = $1 AND subscription_id = $2)`,
		deliveryID, subscriptionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrDeliveryNotFound
	}
	return ErrDeliveryNotRetryable
}

func (r *WebhookRepository) ListDeliveries(ctx context.Context, subscriptionID uuid.UUID, limit int) ([]model.WebhookDelivery, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT id, subscription_id, event_api_id, kafka_partition, kafka_offset,
		status, attempts, last_status_code, last_error, reason, next_retry_at, completed_at, created_at
		FROM webhook_deliveries
		WHERE subscription_id = $1
		ORDER BY created_at DESC, seq DESC
		LIMIT $2`
	rows, err := r.pool.Query(ctx, query, subscriptionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []model.WebhookDelivery
	for rows.Next() {
		var d model.WebhookDelivery
		if err := rows.Scan(
			&d.ID, &d.SubscriptionID, &d.EventApiID, &d.KafkaPartition, &d.KafkaOffset,
			&d.Status, &d.Attempts, &d.LastStatusCode, &d.LastError, &d.Reason,
			&d.NextRetryAt, &d.CompletedAt, &d.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, d)
	}
	return items, nil
}
