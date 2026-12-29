// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { EventApi } from "@/types/event-api"
import { samePolicies, toPolicies, type Policies } from "@/lib/event-api-policies"

/** The settings the Event API page edits, as the update takes them. */
export interface EventApiForm {
  name: string
  description: string
  slug: string
  kafka_connection_id: string
  topic_name: string
  context_path: string
  consumer_group_prefix: string
  auto_offset_reset: string
  rest_produce: boolean
  rest_consume: boolean
  sse_enabled: boolean
  websocket_enabled: boolean
  webhook_enabled: boolean
  schema_validation: boolean
  plugins: Policies
}

export function eventApiForm(ea: EventApi): EventApiForm {
  return {
    name: ea.name,
    description: ea.description,
    slug: ea.slug,
    kafka_connection_id: ea.kafka_connection_id,
    topic_name: ea.topic_name,
    context_path: ea.context_path,
    consumer_group_prefix: ea.consumer_group_prefix,
    auto_offset_reset: ea.auto_offset_reset,
    rest_produce: ea.rest_produce,
    rest_consume: ea.rest_consume,
    sse_enabled: ea.sse_enabled,
    websocket_enabled: ea.websocket_enabled,
    webhook_enabled: ea.webhook_enabled,
    schema_validation: ea.schema_validation,
    plugins: toPolicies(ea.plugins),
  }
}

/** Whether two forms hold the same settings. */
export function sameEventApiForm(a: EventApiForm, b: EventApiForm): boolean {
  const { plugins: pa, ...ra } = a
  const { plugins: pb, ...rb } = b
  return samePolicies(pa, pb) && (Object.keys(ra) as (keyof typeof ra)[]).every((k) => ra[k] === rb[k])
}

/**
 * Whether the form should load the stored Event API: when it is another
 * Event API, or when the form has no edits since it loaded `loaded`. A
 * deploy, an undeploy or a promotion replace the stored Event API, and
 * the edits in progress are kept.
 */
export function shouldLoadForm(current: EventApi, loaded: EventApi | null, form: EventApiForm): boolean {
  return !loaded || loaded.id !== current.id || sameEventApiForm(form, eventApiForm(loaded))
}
