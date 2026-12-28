// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { CreateWebhookRequest } from "@/types/webhook"

export interface WebhookForm {
  url: string
  secret: string
  description: string
  is_active: boolean
  filter_expression: string
  circuit_breaker_threshold: number
}

// webhookPayload is what the webhooks API takes. The signing secret is
// write-only: the form starts it empty, and empty keeps the stored one.
export function webhookPayload(form: WebhookForm): CreateWebhookRequest {
  return {
    url: form.url,
    description: form.description,
    is_active: form.is_active,
    circuit_breaker_threshold: form.circuit_breaker_threshold,
    ...(form.secret ? { secret: form.secret } : {}),
    ...(form.filter_expression ? { filter_expression: form.filter_expression } : {}),
  }
}
