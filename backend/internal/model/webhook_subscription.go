// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// DefaultWebhookRetryPolicy makes four attempts, 10, 30 and 90 seconds
// apart: max_attempts counts every attempt, and the last wait repeats.
const DefaultWebhookRetryPolicy = `{"max_attempts":4,"backoff_seconds":[10,30,90]}`

// WebhookSubscription represents a URL endpoint that receives Kafka messages via HTTP POST.
type WebhookSubscription struct {
	ID         uuid.UUID `json:"id"`
	EventApiID uuid.UUID `json:"event_api_id"`
	URL        string    `json:"url"`
	// Secret signs the deliveries. It is write-only, and stored sealed
	// with GATEWAY_CONFIG_KEY when it is set.
	Secret      string          `json:"-"`
	SecretSet   bool            `json:"secret_set"`
	Description string          `json:"description"`
	Headers     json.RawMessage `json:"headers"`
	RetryPolicy json.RawMessage `json:"retry_policy"`
	IsActive    bool            `json:"is_active"`
	// Ordered sends one message at a time per message key.
	Ordered bool `json:"ordered"`
	// Advanced features
	FilterExpression        string     `json:"filter_expression"`
	CircuitBreakerThreshold int        `json:"circuit_breaker_threshold"`
	CircuitStatus           string     `json:"circuit_status"`
	CircuitOpenedAt         *time.Time `json:"circuit_opened_at,omitempty"`
	ConsecutiveFailures     int        `json:"consecutive_failures"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
}

// WebhookDelivery represents a single delivery attempt log entry.
type WebhookDelivery struct {
	ID             uuid.UUID `json:"id"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	EventApiID     uuid.UUID `json:"event_api_id"`
	KafkaPartition int32     `json:"kafka_partition"`
	KafkaOffset    int64     `json:"kafka_offset"`
	Status         string    `json:"status"`
	Attempts       int       `json:"attempts"`
	LastStatusCode *int      `json:"last_status_code,omitempty"`
	LastError      *string   `json:"last_error,omitempty"`
	// Reason says why a delivery can or could not be sent: skipped with
	// subscription_inactive or circuit_open, or no_payload for one kept
	// from before the outbox, which cannot be retried.
	Reason      *string    `json:"reason,omitempty"`
	NextRetryAt *time.Time `json:"next_retry_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}
