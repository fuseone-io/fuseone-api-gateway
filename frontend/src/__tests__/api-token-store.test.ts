// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"
import { useApiTokenStore } from "@/stores/api-token-store"
import type { ApiToken } from "@/types/api-token"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { listApiTokens: vi.fn(), revokeApiToken: vi.fn() } }
})
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const token = (id: string, owner: string): ApiToken => ({
  id, name: id, description: "", owner_id: owner, owner_username: owner, prefix: "fogw_" + id,
  permissions: ["routes:read"], expires_at: "2027-03-30T12:00:00Z", created_at: "2026-12-30T12:00:00Z",
  status: "active",
})

beforeEach(() => useApiTokenStore.setState({ ownerId: null, tokens: [], loading: false }))
afterEach(() => vi.resetAllMocks())

describe("API token store", () => {
  it("shows the tokens of the owner asked last, whatever answers first", async () => {
    let first: (t: ApiToken[]) => void = () => {}
    vi.mocked(api.listApiTokens)
      .mockReturnValueOnce(new Promise((r) => { first = r }))
      .mockResolvedValueOnce([token("b1", "bob")])
    const leaving = useApiTokenStore.getState().load(null)
    await useApiTokenStore.getState().load("bob")
    first([token("a1", "ana")])
    await leaving
    expect(api.listApiTokens).toHaveBeenNthCalledWith(1, undefined)
    expect(api.listApiTokens).toHaveBeenNthCalledWith(2, "bob")
    expect(useApiTokenStore.getState()).toMatchObject({ ownerId: "bob", loading: false })
    expect(useApiTokenStore.getState().tokens.map((t) => t.id)).toEqual(["b1"])
  })

  it("keeps a new token without its secret, first, and a revocation as answered", async () => {
    useApiTokenStore.setState({ ownerId: null, tokens: [token("a1", "ana")] })
    useApiTokenStore.getState().added({ ...token("a2", "ana"), token: "fogw_secret" })
    expect(useApiTokenStore.getState().tokens.map((t) => t.id)).toEqual(["a2", "a1"])
    expect(JSON.stringify(useApiTokenStore.getState())).not.toContain("fogw_secret")
    vi.mocked(api.revokeApiToken).mockResolvedValue({ ...token("a1", "ana"), status: "revoked" })
    await useApiTokenStore.getState().revoke("a1")
    expect(useApiTokenStore.getState().tokens.find((t) => t.id === "a1")?.status).toBe("revoked")
  })
})

describe("mutations racing a token list", () => {
  it("discards a create result for an owner left behind", async () => {
    vi.mocked(api.listApiTokens).mockResolvedValue([token("b1", "bob")])
    await useApiTokenStore.getState().load("bob")
    useApiTokenStore.getState().added({ ...token("a1", "ana"), token: "sample" })
    expect(useApiTokenStore.getState().tokens.map((t) => t.id)).toEqual(["b1"])
  })

  it("keeps a new row, a revocation and unrelated rows when an older list arrives last", async () => {
    let answer!: (tokens: ApiToken[]) => void
    vi.mocked(api.listApiTokens).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const old = token("a1", "ana")
    const store = useApiTokenStore.getState()
    const pending = store.load("ana")
    store.added({ ...token("new", "ana"), token: "one-time" })
    vi.mocked(api.revokeApiToken).mockResolvedValue({ ...old, status: "revoked" })
    await store.revoke(old.id)
    answer([old, token("a2", "ana")])
    await pending
    const state = useApiTokenStore.getState()
    expect(state.tokens.map((t) => t.id)).toEqual(["new", "a1", "a2"])
    expect(state.tokens.find((t) => t.id === "a1")?.status).toBe("revoked")
    expect(JSON.stringify(state)).not.toContain("one-time")
  })
})
