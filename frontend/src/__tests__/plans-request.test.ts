// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest"
import { acknowledgeIssuedPlanKey, discardIssuedPlanKeys, issuedPlanKey, issuePlanKey } from "@/lib/issued-plan-keys"
import { api } from "@/lib/api-client"
import { useEnvironmentStore } from "@/stores/environment-store"

type Call = { url: string; init: RequestInit; answer: (status: number, body: unknown) => void }

function heldFetch() {
  const calls: Call[] = []
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init: RequestInit) =>
      new Promise((resolve, reject) => {
        init.signal?.addEventListener("abort", () => reject(init.signal?.reason))
        calls.push({ url, init, answer: (status, body) => resolve(new Response(JSON.stringify(body), { status })) })
      }),
    ),
  )
  return calls
}

const header = (c: Call, name: string) => (c.init.headers as Record<string, string>)[name]

const issued = {
  key: { id: "k1", subscription_id: "s1", hint: "wxyz", created_at: "2027-01-01T00:00:00Z", expires_at: null,
    grace_until: null, replaced_by: null, revoked_at: null },
  token: "fo_pk_" + "a".repeat(43),
}

beforeEach(() => {
  vi.unstubAllGlobals()
  const storage = new Map<string, string>()
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => storage.set(k, v),
    removeItem: (k: string) => storage.delete(k),
  })
  useEnvironmentStore.getState().setActiveEnvironment("env-a")
})

describe("plans requests", () => {
  it("send a change with the version it was made on", async () => {
    const calls = heldFetch()
    void api.publishPlan("api 1", "p1", 3)
    void api.decidePlanSubscription("s1", "approve", 7)
    void api.patchPlan("api 1", "p1", 4, { name: "Gold" })
    expect(calls[0].url).toMatch(/\/api\/v1\/apis\/api%201\/plans\/p1\/publish$/)
    expect(calls[0].init.method).toBe("POST")
    expect(header(calls[0], "If-Match")).toBe('"3"')
    expect(calls[1].url).toMatch(/\/api\/v1\/plan-subscriptions\/s1\/approve$/)
    expect(header(calls[1], "If-Match")).toBe('"7"')
    expect(calls[2].init.method).toBe("PATCH")
    expect(header(calls[2], "If-Match")).toBe('"4"')
    expect(JSON.parse(calls[2].init.body as string)).toEqual({ name: "Gold" })
    // Plans belong to their API; a subscription to an environment.
    expect(header(calls[0], "X-Environment-ID")).toBeUndefined()
    expect(header(calls[1], "X-Environment-ID")).toBe("env-a")
  })

  it("keep an issued key's answer across an environment switch", async () => {
    const calls = heldFetch()
    const issuing = api.issuePlanKey("s1", 2, { rotate: false })
    expect(header(calls[0], "X-Environment-ID")).toBe("env-a")
    expect(header(calls[0], "If-Match")).toBe('"2"')
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    expect(calls[0].init.signal?.aborted ?? false).toBe(false)
    calls[0].answer(201, { data: issued })
    await expect(issuing).resolves.toEqual(issued)
  })

  it("drop a subscriptions list read for the environment left", async () => {
    const calls = heldFetch()
    const listing = api.listPlanSubscriptions({ api_id: "a1" })
    expect(calls[0].url).toMatch(/\/api\/v1\/plan-subscriptions\?api_id=a1$/)
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    await expect(listing).rejects.toBeTruthy()
  })

  it("adhere in the active environment with what the operator stated", async () => {
    const calls = heldFetch()
    const adhering = api.adhereApi("a1", { unlisted_nodes_retired: true, offline_window_seconds: 900 })
    expect(calls[0].url).toMatch(/\/api\/v1\/apis\/a1\/adhesion$/)
    expect(JSON.parse(calls[0].init.body as string)).toEqual({ unlisted_nodes_retired: true, offline_window_seconds: 900 })
    calls[0].answer(200, { data: { state: "transition", activated: true } })
    await expect(adhering).resolves.toMatchObject({ activated: true })
  })

  it("read applications for the account", async () => {
    const calls = heldFetch()
    const listing = api.listPlanApplications()
    expect(calls[0].url).toMatch(/\/api\/v1\/applications$/)
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    calls[0].answer(200, { data: [] })
    await expect(listing).resolves.toEqual([])
  })
})

describe("review db8a6c4: authentication changes", () => {
  it("discards shown, queued and pending keys when a new login replaces the session", async () => {
    const calls = heldFetch()
    const login = async (who: string) => {
      const signingIn = api.login(who, "fixture")
      calls.at(-1)!.answer(200, { data: { access_token: who, refresh_token: "refresh-" + who } })
      await signingIn
    }
    discardIssuedPlanKeys()
    try {
      await login("session-a")
      for (const id of ["s1", "s2"]) {
        const current = issuePlanKey(id, 1, false)
        calls.at(-1)!.answer(201, { data: { key: { ...issued.key, subscription_id: id }, token: "fixture-" + id } })
        await current
      }
      expect(issuedPlanKey()?.subscriptionId).toBe("s1")
      const pending = issuePlanKey("s3", 1, true)
      const late = calls.at(-1)!
      await login("session-b")
      expect(localStorage.getItem("access_token")).toBe("session-b")
      expect.soft(issuedPlanKey()?.subscriptionId).toBeUndefined()
      // Check the pending rotation in isolation, even if older keys survived.
      acknowledgeIssuedPlanKey()
      acknowledgeIssuedPlanKey()
      expect(issuedPlanKey()).toBeNull()
      late.answer(201, { data: { key: { ...issued.key, subscription_id: "s3" }, token: "fixture-s3" } })
      await pending
      expect(issuedPlanKey()?.subscriptionId).toBeUndefined()
    } finally {
      discardIssuedPlanKeys()
    }
  })
})
