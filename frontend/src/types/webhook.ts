// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface WebhookSubscription {
  id: string
  event_api_id: string
  url: string
  // The signing secret is write-only: reads say whether one is set.
  secret_set: boolean
  description: string
  headers: Record<string, string>
  retry_policy: RetryPolicy
  is_active: boolean
  // ordered sends one message at a time per message key.
  ordered: boolean
  filter_expression: string
  circuit_breaker_threshold: number
  circuit_status: "closed" | "open" | "half-open"
  circuit_opened_at?: string
  consecutive_failures: number
  created_at: string
  updated_at: string
}

// max_attempts counts every attempt; backoff_seconds[i] is the wait after
// attempt i+1, and the last wait repeats.
export interface RetryPolicy {
  max_attempts: number
  backoff_seconds: number[]
}

// Why a delivery was skipped, or cannot be retried (no_payload).
export type WebhookDeliveryReason = "subscription_inactive" | "circuit_open" | "no_payload"

export interface WebhookDelivery {
  id: string
  subscription_id: string
  event_api_id: string
  kafka_partition: number
  kafka_offset: number
  status: "pending" | "success" | "failed" | "skipped"
  attempts: number
  last_status_code?: number
  last_error?: string
  reason?: WebhookDeliveryReason
  next_retry_at?: string
  completed_at?: string
  created_at: string
}

export interface CreateWebhookRequest {
  url: string
  secret?: string
  description?: string
  headers?: Record<string, string>
  retry_policy?: RetryPolicy
  is_active?: boolean
  ordered?: boolean
  filter_expression?: string
  circuit_breaker_threshold?: number
}

export interface UpdateWebhookRequest {
  url?: string
  secret?: string
  description?: string
  headers?: Record<string, string>
  retry_policy?: RetryPolicy
  is_active?: boolean
  ordered?: boolean
  filter_expression?: string
  circuit_breaker_threshold?: number
}
