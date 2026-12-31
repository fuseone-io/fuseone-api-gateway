// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { ApiError, portalApi, type DeveloperProfile } from "@/lib/api-client"
import { useAuthStore } from "@/stores/auth-store"

// The store keeps the session in localStorage: an in-memory one here.
vi.hoisted(() => {
  const saved = new Map<string, string>()
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => saved.get(k) ?? null,
    setItem: (k: string, v: string) => void saved.set(k, v),
    removeItem: (k: string) => void saved.delete(k),
  })
})
vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, portalApi: { getProfile: vi.fn() } }
})

const user = { id: "u1", username: "ana", email: "ana@example.com", full_name: "Ana", role: "developer" }
const profile: DeveloperProfile = {
  id: "u1",
  username: "ana",
  email: "ana@example.com",
  display_name: "Ana",
  active_subscriptions: 0,
  total_api_keys: 0,
  created_at: "2026-12-29T10:00:00Z",
}

function signIn() {
  useAuthStore.getState().setAuth({ token: "t", refresh_token: "r", user })
}

afterEach(() => {
  useAuthStore.getState().logout()
  vi.clearAllMocks()
})

describe("portal access", () => {
  it("is unknown until the profile is read", () => {
    signIn()
    expect(useAuthStore.getState().portalAccess).toBe("unknown")
  })

  it("is granted once the profile is read", async () => {
    signIn()
    vi.mocked(portalApi.getProfile).mockResolvedValue(profile)
    await useAuthStore.getState().fetchProfile()
    expect(useAuthStore.getState().portalAccess).toBe("granted")
  })

  it("is denied when the account's role lacks the portal permission", async () => {
    signIn()
    vi.mocked(portalApi.getProfile).mockRejectedValue(
      new ApiError(403, "Forbidden", { error: { code: "FORBIDDEN", message: "Insufficient permissions" } }),
    )
    await expect(useAuthStore.getState().fetchProfile()).rejects.toBeInstanceOf(ApiError)
    expect(useAuthStore.getState().portalAccess).toBe("denied")
  })

  it("does not take another failure for a refusal", async () => {
    signIn()
    vi.mocked(portalApi.getProfile).mockRejectedValue(new ApiError(403, "Forbidden", { error: { message: "other" } }))
    await expect(useAuthStore.getState().fetchProfile()).rejects.toBeInstanceOf(ApiError)
    expect(useAuthStore.getState().portalAccess).toBe("unknown")
  })

  it("does not take an earlier session's refusal for the current one's", async () => {
    signIn()
    let refuse: (err: unknown) => void = () => {}
    vi.mocked(portalApi.getProfile).mockReturnValue(new Promise((_, reject) => (refuse = reject)))
    const read = useAuthStore.getState().fetchProfile()
    useAuthStore.getState().logout()
    useAuthStore.getState().setAuth({ token: "t2", refresh_token: "r2", user })
    refuse(new ApiError(403, "Forbidden", { error: { code: "FORBIDDEN" } }))
    await expect(read).rejects.toBeInstanceOf(ApiError)
    expect(useAuthStore.getState().portalAccess).toBe("unknown")
  })

  it("starts over on the next sign-in", async () => {
    signIn()
    vi.mocked(portalApi.getProfile).mockRejectedValue(new ApiError(403, "Forbidden", { error: { code: "FORBIDDEN" } }))
    await useAuthStore.getState().fetchProfile().catch(() => {})
    useAuthStore.getState().logout()
    signIn()
    expect(useAuthStore.getState().portalAccess).toBe("unknown")
  })
})
