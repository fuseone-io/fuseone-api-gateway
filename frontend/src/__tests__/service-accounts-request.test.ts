// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"
import { useEnvironmentStore } from "@/stores/environment-store"

// Service accounts belong to no environment: an answer that arrives after
// the tab switched environment is still theirs, and a token's secret is
// shown that once.
function heldFetch() {
  const calls: { url: string; init: RequestInit; answer: (status: number, body: unknown) => void }[] = []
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

describe("service account requests", () => {
  it("go where the server serves them, without an environment", async () => {
    const calls = heldFetch()
    const expires = "2027-03-30T12:00:00Z"
    void api.listServiceAccounts()
    void api.getServiceAccount("s 1")
    void api.createServiceAccount({ username: "ci", display_name: "CI", description: "", role_id: "r1" })
    void api.updateServiceAccount("s 1", { description: "prod" })
    void api.retireServiceAccount("s 1")
    void api.listServiceAccountTokens("s 1")
    void api.createServiceAccountToken("s 1", { name: "ci", permissions: ["routes:read"], expires_at: expires })
    void api.revokeServiceAccountToken("s 1", "t 1")
    void api.listAssignableRoles()
    expect(calls.map((c) => `${c.init.method ?? "GET"} ${c.url.replace(/^.*?\/api\//, "/api/")}`)).toEqual([
      "GET /api/service-accounts",
      "GET /api/service-accounts/s%201",
      "POST /api/service-accounts",
      "PATCH /api/service-accounts/s%201",
      "DELETE /api/service-accounts/s%201",
      "GET /api/service-accounts/s%201/tokens",
      "POST /api/service-accounts/s%201/tokens",
      "DELETE /api/service-accounts/s%201/tokens/t%201",
      "GET /api/service-accounts/roles",
    ])
    for (const c of calls) {
      expect((c.init.headers as Record<string, string>)["X-Environment-ID"]).toBeUndefined()
    }
    expect(JSON.parse(String(calls[3].init.body))).toEqual({ description: "prod" })
    expect(JSON.parse(String(calls[6].init.body))).toEqual({ name: "ci", permissions: ["routes:read"], expires_at: expires })
    for (const c of calls) c.answer(200, { data: [] })
  })

  it("keep an issuance's answer across an environment switch", async () => {
    const calls = heldFetch()
    const issuing = api.createServiceAccountToken("s1", { name: "ci", permissions: ["routes:read"], expires_at: "2027-03-30T12:00:00Z" })
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    expect(calls[0].init.signal?.aborted ?? false).toBe(false)
    calls[0].answer(201, { data: { id: "t1", token: "fogw_secret" } })
    await expect(issuing).resolves.toMatchObject({ id: "t1", token: "fogw_secret" })
  })

  it("answer lists as lists", async () => {
    const calls = heldFetch()
    const accounts = api.listServiceAccounts()
    const tokens = api.listServiceAccountTokens("s1")
    const roles = api.listAssignableRoles()
    for (const c of calls) c.answer(200, { data: null })
    await expect(accounts).resolves.toEqual([])
    await expect(tokens).resolves.toEqual([])
    await expect(roles).resolves.toEqual([])
  })
})
