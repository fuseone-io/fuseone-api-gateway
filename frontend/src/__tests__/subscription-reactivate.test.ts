// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"

function answer(body: unknown) {
  vi.stubGlobal("localStorage", { getItem: () => null, setItem: () => {}, removeItem: () => {} })
  const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status: 200 }))
  vi.stubGlobal("fetch", fetch)
  return fetch
}

describe("subscription transitions", () => {
  afterEach(() => vi.unstubAllGlobals())

  it("reactivates a suspended subscription, not approves it", async () => {
    const fetch = answer({ data: { id: "s1", status: "active" } })
    const result = await api.reactivateSubscription("s1")
    expect(fetch).toHaveBeenCalledWith(
      expect.stringContaining("/api/subscriptions/s1/reactivate"),
      expect.objectContaining({ method: "POST" }),
    )
    expect(result).toEqual({ subscription: { id: "s1", status: "active" }, planSyncFailed: 0, planLeftManual: 0 })
  })

  it("tells in how many environments the plan could not be synced", async () => {
    answer({ data: { id: "s1", status: "revoked" }, plan_sync_failed: 2 })
    const result = await api.revokeSubscription("s1")
    expect(result).toEqual({ subscription: { id: "s1", status: "revoked" }, planSyncFailed: 2, planLeftManual: 0 })
  })

  it("tells in how many environments a group set by hand kept the plan out", async () => {
    answer({ data: { id: "s1", status: "active" }, plan_sync_failed: 0, plan_left_manual: 1 })
    const result = await api.reviewSubscription("s1", { action: "approve" })
    expect(result).toEqual({ subscription: { id: "s1", status: "active" }, planSyncFailed: 0, planLeftManual: 1 })
  })
})
