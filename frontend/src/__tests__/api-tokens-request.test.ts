// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"
import { useEnvironmentStore } from "@/stores/environment-store"

// API tokens belong to the account, not to an environment: an answer that
// arrives after the tab switched environment is still theirs. Losing the
// answer to a creation would lose its secret, shown that once.
function heldFetch() {
  const calls: { url: string; init: RequestInit; answer: (status: number, body: unknown) => void }[] = []
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init: RequestInit) =>
      new Promise((resolve, reject) => {
        init.signal?.addEventListener("abort", () => reject(init.signal?.reason))
        calls.push({
          url,
          init,
          answer: (status, body) => resolve(new Response(JSON.stringify(body), { status })),
        })
      }),
    ),
  )
  return calls
}

const created = {
  id: "t1",
  name: "ci",
  description: "",
  owner_id: "u1",
  owner_username: "ana",
  prefix: "fogw_abcdefg",
  permissions: ["routes:read"],
  expires_at: "2027-03-30T12:00:00Z",
  created_at: "2026-12-30T12:00:00Z",
  status: "active",
  token: "fogw_abcdefg0123456789012345678901234567890123",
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

describe("API token requests", () => {
  it("keep a creation's answer across an environment switch", async () => {
    const calls = heldFetch()
    const creating = api.createApiToken({ name: "ci", permissions: ["routes:read"], expires_at: created.expires_at })
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    calls[0].answer(201, { data: created })
    await expect(creating).resolves.toMatchObject({ id: "t1", token: created.token })
  })

  it("keep listing and revoking across an environment switch", async () => {
    const calls = heldFetch()
    const listing = api.listApiTokens()
    const revoking = api.revokeApiToken("t1")
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    expect(calls[0].init.signal?.aborted ?? false).toBe(false)
    calls[0].answer(200, { data: [] })
    calls[1].answer(200, { data: { ...created, token: undefined, status: "revoked" } })
    await expect(listing).resolves.toEqual([])
    await expect(revoking).resolves.toMatchObject({ status: "revoked" })
  })

  it("send no environment, and the owner only when asked", async () => {
    const calls = heldFetch()
    void api.listApiTokens("u 2")
    const headers = calls[0].init.headers as Record<string, string>
    expect(headers["X-Environment-ID"]).toBeUndefined()
    expect(calls[0].url).toMatch(/\/api\/api-tokens\?owner_id=u%202$/)
    calls[0].answer(200, { data: [] })
  })
})
