// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest"
import { acknowledgeIssuedPlanKey, discardIssuedPlanKeys, issuedPlanKey, issuePlanKey } from "@/lib/issued-plan-keys"
import { api } from "@/lib/api-client"
import { useEnvironmentStore } from "@/stores/environment-store"
import { usePlansStore } from "@/stores/plans-store"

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

describe("plan keys follow the session", () => {
  const answerKey = (calls: Call[], id: string) =>
    calls.at(-1)!.answer(201, { data: { key: { ...issued.key, subscription_id: id }, token: "fixture-" + id } })
  const issueOne = async (calls: Call[], id: string) => {
    const issuing = issuePlanKey(id, 1, false)
    answerKey(calls, id)
    await issuing
  }
  const otherTab = (key: string, oldValue: string | null, newValue: string | null) =>
    window.dispatchEvent(new StorageEvent("storage", { key, oldValue, newValue }))
  const tokens = { data: { access_token: "access-2", refresh_token: "refresh-2" } }

  beforeEach(() => discardIssuedPlanKeys())

  it("forgets every key, and a reply still to come, when another tab signs out", async () => {
    const calls = heldFetch()
    await issueOne(calls, "s1")
    const pending = issuePlanKey("s2", 1, false)
    otherTab("access_token", "access-1", null)
    expect(issuedPlanKey()).toBeNull()
    answerKey(calls, "s2")
    await pending
    expect(issuedPlanKey()).toBeNull()
  })

  it("forgets them when another tab starts a new session, not when it only renews the token", async () => {
    const calls = heldFetch()
    await issueOne(calls, "s1")
    otherTab("access_token", "access-1", "access-2")
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    otherTab("session_id", "one", "two")
    expect(issuedPlanKey()).toBeNull()
  })

  it("forgets them when every key of the storage is cleared elsewhere", async () => {
    const calls = heldFetch()
    await issueOne(calls, "s1")
    otherTab(null as unknown as string, null, null)
    expect(issuedPlanKey()).toBeNull()
  })

  it("forgets them when the session expires", async () => {
    const calls = heldFetch()
    await issueOne(calls, "s1")
    const listing = api.listPlans("a1")
    calls.at(-1)!.answer(401, { error: { code: "UNAUTHORIZED", message: "expired" } })
    await expect(listing).rejects.toThrow()
    expect(issuedPlanKey()).toBeNull()
  })

  it("forgets them when a sign-in through an identity provider replaces the session", async () => {
    const calls = heldFetch()
    await issueOne(calls, "s1")
    const signing = api.oauthCallback("google", "code", "state", "binding", "http://localhost/cb")
    calls.at(-1)!.answer(200, tokens)
    await signing
    expect(localStorage.getItem("access_token")).toBe("access-2")
    expect(issuedPlanKey()).toBeNull()
  })

  it("keeps them when this tab renews its token, and a sign-in elsewhere ends them in this tab too", async () => {
    const calls = heldFetch()
    localStorage.setItem("refresh_token", "refresh-1")
    await issueOne(calls, "s1")
    const renewing = api.refresh()
    calls.at(-1)!.answer(200, tokens)
    await renewing
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    // A sign-in marks a new session for the other tabs to see.
    const before = localStorage.getItem("session_id")
    const signing = api.login("someone", "fixture")
    calls.at(-1)!.answer(200, tokens)
    await signing
    expect(localStorage.getItem("session_id")).toBeTruthy()
    expect(localStorage.getItem("session_id")).not.toBe(before)
    api.logout()
    expect(localStorage.getItem("session_id")).toBeNull()
  })
})

describe("review d7c1aae: account boundaries", () => {
  const login = async (calls: Call[], id: string) => {
    const next = api.login(id, "fixture")
    calls.at(-1)!.answer(200, { data: { access_token: id, refresh_token: "refresh-" + id } })
    await next
  }

  beforeEach(() => {
    usePlansStore.getState().reset()
    discardIssuedPlanKeys()
  })

  it("does not let a delayed 401 from the previous session sign out the current user or discard a new key", async () => {
    const calls = heldFetch()
    await login(calls, "session-a")
    const pending = api.listPlans("a1")
    const stale = calls.at(-1)!
    await login(calls, "session-b")
    const current = issuePlanKey("s1", 1, false)
    calls.at(-1)!.answer(201, { data: { ...issued, token: "fixture" } })
    await current
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    stale.answer(401, { error: { code: "UNAUTHORIZED", message: "expired" } })
    await expect(pending).rejects.toThrow()
    expect.soft(localStorage.getItem("access_token")).toBe("session-b")
    expect.soft(issuedPlanKey()?.subscriptionId).toBe("s1")
    discardIssuedPlanKeys()
  })

  it("drops the previous session's applications and a pending read on a new login", async () => {
    const calls = heldFetch()
    await login(calls, "session-a")
    const first = usePlansStore.getState().loadApplications()
    calls.at(-1)!.answer(200, { data: [{ id: "old", name: "First" }] })
    await first
    expect(usePlansStore.getState().applications.map(a => a.id)).toEqual(["old"])
    const pending = usePlansStore.getState().loadApplications()
    const prior = calls.at(-1)!
    await login(calls, "session-b")
    expect.soft(usePlansStore.getState().applications.map(a => a.id)).toEqual([])
    prior.answer(200, { data: [{ id: "late", name: "Second" }] })
    await pending
    expect.soft(usePlansStore.getState().applications.map(a => a.id)).toEqual([])
    usePlansStore.getState().reset()
  })
})

describe("a 401 belongs to the credential it was sent with", () => {
  beforeEach(() => discardIssuedPlanKeys())

  it("leaves the session alone when this tab renewed the token since the request left", async () => {
    const calls = heldFetch()
    const signing = api.login("someone", "fixture")
    calls.at(-1)!.answer(200, { data: { access_token: "access-1", refresh_token: "refresh-1" } })
    await signing
    const issuing = issuePlanKey("s1", 1, false)
    calls.at(-1)!.answer(201, { data: { ...issued, token: "fixture" } })
    await issuing
    const listing = api.listPlans("a1")
    const late = calls.at(-1)!
    const renewing = api.refresh()
    calls.at(-1)!.answer(200, { data: { access_token: "access-2", refresh_token: "refresh-2" } })
    await renewing
    late.answer(401, { error: { code: "UNAUTHORIZED", message: "expired" } })
    await expect(listing).rejects.toThrow()
    expect(localStorage.getItem("access_token")).toBe("access-2")
    expect(localStorage.getItem("session_id")).toBeTruthy()
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
  })

  it("still ends the session when the credential it was sent with is the current one", async () => {
    const calls = heldFetch()
    const signing = api.login("someone", "fixture")
    calls.at(-1)!.answer(200, { data: { access_token: "access-1", refresh_token: "refresh-1" } })
    await signing
    const listing = api.listPlans("a1")
    calls.at(-1)!.answer(401, { error: { code: "UNAUTHORIZED", message: "expired" } })
    await expect(listing).rejects.toThrow()
    expect(localStorage.getItem("access_token")).toBeNull()
    expect(localStorage.getItem("session_id")).toBeNull()
  })
})
