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
  websocket_publish: boolean
  websocket_allowed_origins: string[]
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
    websocket_publish: ea.websocket_publish,
    websocket_allowed_origins: ea.websocket_allowed_origins ?? [],
    webhook_enabled: ea.webhook_enabled,
    schema_validation: ea.schema_validation,
    plugins: toPolicies(ea.plugins),
  }
}

/** An omitted field stays unchanged on the server. In particular, sending
 * plugins: {} or websocket_allowed_origins: [] clears the whole collection. */
export function eventApiChanges(form: EventApiForm, base: EventApiForm): Partial<EventApiForm> {
  const { plugins, websocket_allowed_origins: origins, ...settings } = form
  const changes: Partial<EventApiForm> = {}
  for (const key of Object.keys(settings) as (keyof typeof settings)[]) {
    if (settings[key] !== base[key]) Object.assign(changes, { [key]: settings[key] })
  }
  const saved = base.websocket_allowed_origins
  if (origins.length !== saved.length || origins.some((origin, i) => origin !== saved[i])) {
    changes.websocket_allowed_origins = origins
  }
  if (!samePolicies(plugins, base.plugins)) changes.plugins = plugins
  return changes
}

/** Reapply local edits to the latest server response, including individual
 * plugin additions, edits and removals. */
export function refreshEventApiForm(current: EventApi, loaded: EventApi | null, form: EventApiForm): EventApiForm {
  const latest = eventApiForm(current)
  if (!loaded || loaded.id !== current.id) return latest
  const base = eventApiForm(loaded)
  const changes = eventApiChanges(form, base)
  if (changes.plugins) {
    const merged = { ...latest.plugins }
    for (const name of Object.keys(base.plugins)) {
      if (!Object.hasOwn(form.plugins, name)) delete merged[name]
    }
    for (const [name, config] of Object.entries(form.plugins)) {
      if (!samePolicies({ [name]: config }, { [name]: base.plugins[name] })) merged[name] = config
    }
    changes.plugins = merged
  }
  return { ...latest, ...changes }
}
