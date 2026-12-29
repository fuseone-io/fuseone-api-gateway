// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

// RetryPolicy says how often a delivery is attempted. MaxAttempts counts
// every attempt, the first included. BackoffSeconds[i] is the wait after
// attempt i+1; the last value repeats.
type RetryPolicy struct {
	MaxAttempts    int   `json:"max_attempts"`
	BackoffSeconds []int `json:"backoff_seconds"`
}

// DefaultRetryPolicy makes four attempts, 10, 30 and 90 seconds apart.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 4, BackoffSeconds: []int{10, 30, 90}}
}

// Normalized fills in what the policy leaves out from the default.
func (p RetryPolicy) Normalized() RetryPolicy {
	def := DefaultRetryPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = def.MaxAttempts
	}
	if len(p.BackoffSeconds) == 0 {
		p.BackoffSeconds = def.BackoffSeconds
	}
	return p
}

// Backoff is the wait after attempt n, counted from 1.
func (p RetryPolicy) Backoff(n int) time.Duration {
	waits := p.Normalized().BackoffSeconds
	i := min(max(n-1, 0), len(waits)-1)
	return time.Duration(max(waits[i], 1)) * time.Second
}

type WebhookSubscription struct {
	ID          uuid.UUID         `json:"id"`
	EventApiID  uuid.UUID         `json:"event_api_id"`
	URL         string            `json:"url"`
	Secret      string            `json:"-"`
	Description string            `json:"description"`
	Headers     map[string]string `json:"headers"`
	RetryPolicy RetryPolicy       `json:"retry_policy"`
	IsActive    bool              `json:"is_active"`
	// Advanced features
	FilterExpression       string     `json:"filter_expression"`
	CircuitBreakerThreshold int       `json:"circuit_breaker_threshold"`
	CircuitStatus          string     `json:"circuit_status"` // closed, open, half-open
	CircuitOpenedAt        *time.Time `json:"circuit_opened_at,omitempty"`
	ConsecutiveFailures    int        `json:"consecutive_failures"`
	// Ordered sends one message at a time per message key, and per
	// subscription for messages without a key.
	Ordered                bool       `json:"ordered"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

type WebhookDelivery struct {
	ID             uuid.UUID  `json:"id"`
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	EventApiID     uuid.UUID  `json:"event_api_id"`
	Partition int32 `json:"partition"`
	Offset    int64 `json:"offset"`
	Status         string     `json:"status"` // pending, success, failed
	Attempts       int        `json:"attempts"`
	LastStatusCode *int       `json:"last_status_code,omitempty"`
	LastError      *string    `json:"last_error,omitempty"`
	NextRetryAt    *time.Time `json:"next_retry_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}
