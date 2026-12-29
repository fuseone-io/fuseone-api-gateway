// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { eventApiForm, sameEventApiForm, shouldLoadForm } from "@/lib/event-api-form"
import type { EventApi } from "@/types/event-api"

const api = (over: Partial<EventApi> = {}): EventApi => ({
  id: "orders", name: "Orders", description: "", slug: "orders", kafka_connection_id: "k", topic_name: "orders",
  rest_produce: true, rest_consume: false, sse_enabled: true, websocket_enabled: false, webhook_enabled: false,
  context_path: "/events", plugins: { "key-auth": { header: "apikey", hide_credentials: true } },
  consumer_group_prefix: "g", auto_offset_reset: "latest", schema_validation: false, status: "draft",
  created_at: "", updated_at: "", deployments: [], ...over,
})

describe("event API form", () => {
  it("compares the settings, whatever the order of the policies' keys", () => {
    const a = eventApiForm(api())
    const b = eventApiForm(api({ plugins: { "key-auth": { hide_credentials: true, header: "apikey" } } }))
    expect(sameEventApiForm(a, b)).toBe(true)
    expect(sameEventApiForm(a, { ...a, sse_enabled: false })).toBe(false)
    expect(sameEventApiForm(a, { ...a, plugins: {} })).toBe(false)
  })

  it("loads another Event API, or a newer one while the form has no edits", () => {
    const loaded = api()
    const untouched = eventApiForm(loaded)
    const edited = { ...untouched, name: "Orders v2" }
    const deployed = api({ status: "active" })
    expect(shouldLoadForm(loaded, null, untouched)).toBe(true)
    expect(shouldLoadForm(deployed, loaded, untouched)).toBe(true)
    expect(shouldLoadForm(deployed, loaded, edited)).toBe(false)
    expect(shouldLoadForm(api({ id: "payments" }), loaded, edited)).toBe(true)
  })
})
