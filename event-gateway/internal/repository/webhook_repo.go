// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/sealing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

type WebhookRepository struct {
	pool   *pgxpool.Pool
	logger *zap.Logger
	sealer *sealing.Sealer
}

func NewWebhookRepository(pool *pgxpool.Pool, logger *zap.Logger) *WebhookRepository {
	return &WebhookRepository{pool: pool, logger: logger}
}

const webhookSubCols = `id, event_api_id, url, secret, description, headers, retry_policy,
	is_active, filter_expression, circuit_breaker_threshold, circuit_status,
	circuit_opened_at, consecutive_failures, ordered, created_at, updated_at`

func scanWebhookSub(scan func(dest ...any) error) (model.WebhookSubscription, error) {
	var sub model.WebhookSubscription
	var headersJSON, retryJSON []byte
	err := scan(
		&sub.ID, &sub.EventApiID, &sub.URL, &sub.Secret, &sub.Description,
		&headersJSON, &retryJSON,
		&sub.IsActive, &sub.FilterExpression, &sub.CircuitBreakerThreshold, &sub.CircuitStatus,
		&sub.CircuitOpenedAt, &sub.ConsecutiveFailures, &sub.Ordered, &sub.CreatedAt, &sub.UpdatedAt,
	)
	if err != nil {
		return sub, err
	}
	if headersJSON != nil {
		json.Unmarshal(headersJSON, &sub.Headers)
	}
	if retryJSON != nil {
		json.Unmarshal(retryJSON, &sub.RetryPolicy)
	}
	if sub.Headers == nil {
		sub.Headers = make(map[string]string)
	}
	sub.RetryPolicy = sub.RetryPolicy.Normalized()
	if sub.CircuitStatus == "" {
		sub.CircuitStatus = "closed"
	}
	if sub.CircuitBreakerThreshold <= 0 {
		sub.CircuitBreakerThreshold = 5
	}
	return sub, nil
}

// ListActiveByEventApiID returns all active webhook subscriptions for a given Event API.
func (r *WebhookRepository) ListActiveByEventApiID(ctx context.Context, eventApiID uuid.UUID) ([]model.WebhookSubscription, error) {
	query := `SELECT ` + webhookSubCols + ` FROM webhook_subscriptions
		WHERE event_api_id = $1 AND is_active = true ORDER BY created_at`
	rows, err := r.pool.Query(ctx, query, eventApiID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subs []model.WebhookSubscription
	for rows.Next() {
		sub, err := scanWebhookSub(rows.Scan)
		if err != nil {
			return nil, err
		}
		if sub.Secret, err = open(r.sealer, "webhook subscription "+sub.ID.String()+" secret", sub.Secret); err != nil {
			// Never deliver unsigned what should be signed.
			r.logger.Error("webhook subscription skipped", zap.Error(err))
			continue
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// GetSubscriptionByID returns a single subscription by ID.
func (r *WebhookRepository) GetSubscriptionByID(ctx context.Context, id uuid.UUID) (*model.WebhookSubscription, error) {
	query := `SELECT ` + webhookSubCols + ` FROM webhook_subscriptions WHERE id = $1`
	sub, err := scanWebhookSub(func(dest ...any) error {
		return r.pool.QueryRow(ctx, query, id).Scan(dest...)
	})
	if err != nil {
		return nil, err
	}
	if sub.Secret, err = open(r.sealer, "webhook subscription "+sub.ID.String()+" secret", sub.Secret); err != nil {
		return nil, err
	}
	return &sub, nil
}
