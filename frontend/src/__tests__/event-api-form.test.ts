// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { eventApiForm, eventApiChanges, refreshEventApiForm } from "@/lib/event-api-form"
import type { EventApi } from "@/types/event-api"

const api = (over: Partial<EventApi> = {}): EventApi => ({
  id: "orders", name: "Orders", description: "", slug: "orders", kafka_connection_id: "k", topic_name: "orders",
  rest_produce: true, rest_consume: false, sse_enabled: true, websocket_enabled: false, webhook_enabled: false,
  websocket_publish: false, websocket_allowed_origins: ["https://app.example.com"],
  context_path: "/events", plugins: { "key-auth": { header: "apikey", hide_credentials: true } },
  consumer_group_prefix: "g", auto_offset_reset: "latest", schema_validation: false, status: "draft",
  created_at: "", updated_at: "", deployments: [], ...over,
})

describe("event API form", () => {
  it("compares the settings, whatever the order of the policies' keys", () => {
    const a = eventApiForm(api())
    const b = eventApiForm(api({ plugins: { "key-auth": { hide_credentials: true, header: "apikey" } } }))
    expect(eventApiChanges(a, b)).toEqual({})
    expect(eventApiChanges({ ...a, sse_enabled: false }, a)).toEqual({ sse_enabled: false })
    expect(eventApiChanges({ ...a, plugins: {} }, a)).toEqual({ plugins: {} })
  })

  it("edits the WebSocket publishing switch and the allowed origins", () => {
    const a = eventApiForm(api())
    expect(a.websocket_publish).toBe(false)
    expect(a.websocket_allowed_origins).toEqual(["https://app.example.com"])
    expect(eventApiChanges(a, eventApiForm(api()))).toEqual({})
    expect(eventApiChanges({ ...a, websocket_publish: true }, a)).toEqual({ websocket_publish: true })
    for (const origins of [[], ["https://app.example.com", "http://localhost:3000"]]) {
      expect(eventApiChanges({ ...a, websocket_allowed_origins: origins }, a)).toEqual({ websocket_allowed_origins: origins })
    }
  })

  it("loads another Event API, or a newer one while the form has no edits", () => {
    const loaded = api()
    const untouched = eventApiForm(loaded)
    const edited = { ...untouched, name: "Orders v2" }
    const deployed = api({ status: "active", name: "Updated" })
    expect(refreshEventApiForm(loaded, null, edited)).toEqual(untouched)
    expect(refreshEventApiForm(deployed, loaded, untouched)).toEqual(eventApiForm(deployed))
    expect(refreshEventApiForm(deployed, loaded, edited)).toEqual(edited)
    const other = api({ id: "payments", name: "Payments" })
    expect(refreshEventApiForm(other, loaded, edited)).toEqual(eventApiForm(other))
  })

  it("keeps local additions and removals while picking up changes to other plugins", () => {
    const loaded = api({ plugins: { "key-auth": {}, cors: {} } })
    const edited = { ...eventApiForm(loaded), plugins: { "key-auth": {}, "jwt-auth": {} } }
    const current = api({ plugins: { "key-auth": { header: "x-key" }, cors: {}, "basic-auth": {} } })
    expect(refreshEventApiForm(current, loaded, edited).plugins).toEqual({
      "key-auth": { header: "x-key" }, "basic-auth": {}, "jwt-auth": {},
    })
  })
})
