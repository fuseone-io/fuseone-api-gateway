// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"

function answer(body: unknown) {
  vi.stubGlobal("localStorage", { getItem: () => null, setItem: () => {}, removeItem: () => {} })
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status: 200 })))
}

describe("Event API consumer groups", () => {
  afterEach(() => vi.unstubAllGlobals())

  // An Event Gateway from before the fix answers null for a subject without
  // groups; the Event API page reads the list's length.
  it("reads a null list as an empty one", async () => {
    answer({ data: null })
    await expect(api.listConsumerGroups("e1")).resolves.toEqual([])
  })

  it("keeps the groups it receives", async () => {
    const group = { group_id: "fuseone-eg-sse", state: "active", members: 1, total_lag: 0 }
    answer({ data: [group] })
    await expect(api.listConsumerGroups("e1")).resolves.toEqual([group])
  })
})
