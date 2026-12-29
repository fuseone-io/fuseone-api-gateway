// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The webhook form's headers and retry policy, checked as the API checks
// them.

import type { CreateWebhookRequest, RetryPolicy, WebhookDelivery } from "@/types/webhook"

export const DEFAULT_RETRY_POLICY: RetryPolicy = { max_attempts: 4, backoff_seconds: [10, 30, 90] }

const MAX_HEADERS = 32
const MAX_HEADER_NAME = 256
const MAX_HEADER_VALUE = 4096
const MAX_ATTEMPTS = 20
const MAX_WAITS = 20
const MAX_WAIT_SECONDS = 86400

// The Event Gateway sets these on every delivery; HTTP sets the others.
const RESERVED_HEADERS = new Set([
  "content-type",
  "content-length",
  "user-agent",
  "x-delivery-id",
  "x-event-api-id",
  "x-webhook-signature-256",
  "host",
  "connection",
  "transfer-encoding",
  "te",
  "trailer",
  "upgrade",
  "keep-alive",
  "proxy-connection",
])

const TOKEN = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/
const CONTROL = /[\x00-\x08\x0a-\x1f\x7f]/

export interface HeaderRow {
  name: string
  value: string
}

// The message keys of webhookForm in the translations.
export type HeaderError = "headerNameInvalid" | "headerValueInvalid" | "headerReserved" | "headerDuplicate" | "headerTooMany"
export type PolicyError = "retryAttemptsInvalid" | "retryBackoffInvalid"

export function headersToRows(headers: Record<string, string> | undefined | null): HeaderRow[] {
  return Object.entries(headers ?? {}).map(([name, value]) => ({ name, value }))
}

// rowsToHeaders drops rows left blank.
export function rowsToHeaders(
  rows: HeaderRow[],
): { headers: Record<string, string> } | { error: HeaderError; header?: string } {
  const filled = rows.filter((r) => r.name.trim() !== "" || r.value !== "")
  if (filled.length > MAX_HEADERS) return { error: "headerTooMany" }
  const headers: Record<string, string> = {}
  const seen = new Set<string>()
  for (const { name, value } of filled) {
    const lower = name.toLowerCase()
    if (!TOKEN.test(name) || name.length > MAX_HEADER_NAME) return { error: "headerNameInvalid", header: name }
    if (RESERVED_HEADERS.has(lower) || lower.startsWith("proxy-")) return { error: "headerReserved", header: name }
    if (CONTROL.test(value) || value.trim() !== value || value.length > MAX_HEADER_VALUE) {
      return { error: "headerValueInvalid", header: name }
    }
    if (seen.has(lower)) return { error: "headerDuplicate", header: name }
    seen.add(lower)
    headers[name] = value
  }
  return { headers }
}

export function formatBackoff(waits: number[]): string {
  return waits.join(", ")
}

const WHOLE = /^\d+$/

// parseRetryPolicy reads the attempts and the comma-separated waits, in
// seconds, of the form.
export function parseRetryPolicy(attempts: string, waits: string): { policy: RetryPolicy } | { error: PolicyError } {
  const a = attempts.trim()
  const n = Number(a)
  if (!WHOLE.test(a) || n < 1 || n > MAX_ATTEMPTS) return { error: "retryAttemptsInvalid" }
  const parts = waits.split(",").map((w) => w.trim())
  if (parts.length > MAX_WAITS || parts.some((w) => !WHOLE.test(w))) return { error: "retryBackoffInvalid" }
  const seconds = parts.map(Number)
  if (seconds.some((s) => s < 1 || s > MAX_WAIT_SECONDS)) return { error: "retryBackoffInvalid" }
  return { policy: { max_attempts: n, backoff_seconds: seconds } }
}

// A failed or skipped delivery is sent again with its message; one kept
// from before the outbox has none.
export function canRetryDelivery(d: Pick<WebhookDelivery, "status" | "reason">): boolean {
  return (d.status === "failed" || d.status === "skipped") && d.reason !== "no_payload"
}

export interface WebhookForm {
  url: string
  secret: string
  description: string
  is_active: boolean
  filter_expression: string
  circuit_breaker_threshold: number
  headers: Record<string, string>
  retry_policy: RetryPolicy
  ordered: boolean
}

// webhookPayload is what the webhooks API takes. The signing secret is
// write-only: the form starts it empty, and empty keeps the stored one.
export function webhookPayload(form: WebhookForm): CreateWebhookRequest {
  return {
    url: form.url,
    description: form.description,
    is_active: form.is_active,
    circuit_breaker_threshold: form.circuit_breaker_threshold,
    headers: form.headers,
    retry_policy: form.retry_policy,
    ordered: form.ordered,
    ...(form.secret ? { secret: form.secret } : {}),
    ...(form.filter_expression ? { filter_expression: form.filter_expression } : {}),
  }
}
