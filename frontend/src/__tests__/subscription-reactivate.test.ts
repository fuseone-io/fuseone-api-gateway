// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"

describe("subscription reactivation", () => {
  afterEach(() => vi.unstubAllGlobals())

  it("reactivates a suspended subscription, not approves it", async () => {
    vi.stubGlobal("localStorage", { getItem: () => null, setItem: () => {}, removeItem: () => {} })
    const fetch = vi.fn().mockResolvedValue(
      new Response(JSON.stringify({ data: { id: "s1", status: "active" } }), { status: 200 }),
    )
    vi.stubGlobal("fetch", fetch)
    const sub = await api.reactivateSubscription("s1")
    expect(fetch).toHaveBeenCalledWith(
      expect.stringContaining("/api/subscriptions/s1/reactivate"),
      expect.objectContaining({ method: "POST" }),
    )
    expect(sub).toMatchObject({ id: "s1", status: "active" })
  })
})
