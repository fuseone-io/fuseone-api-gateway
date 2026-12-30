// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { ApiError, errorMessage, portalApi } from "@/lib/api-client"

function answer(status: number, body: unknown) {
  const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status }))
  vi.stubGlobal("fetch", fetch)
  return fetch
}

function signedIn(token: string | null) {
  const saved = token ? JSON.stringify({ state: { token } }) : null
  vi.stubGlobal("localStorage", { getItem: () => saved, setItem: () => {}, removeItem: () => {} })
}

afterEach(() => vi.unstubAllGlobals())

describe("portal API client", () => {
  it("issues a subscription's key as its signed-in owner", async () => {
    signedIn("t0k")
    const fetch = answer(201, { data: { key: "fo_k", issued_at: "2026-12-29T12:00:00Z", pending_environments: 1 } })
    const issued = await portalApi.issueKey("s1")
    expect(fetch).toHaveBeenCalledWith(
      expect.stringMatching(/\/api\/portal\/my\/subscriptions\/s1\/key$/),
      expect.objectContaining({ method: "POST", headers: expect.objectContaining({ Authorization: "Bearer t0k" }) }),
    )
    expect(issued).toEqual({ key: "fo_k", issued_at: "2026-12-29T12:00:00Z", pending_environments: 1 })
  })

  it("updates the profile's display name", async () => {
    signedIn("t0k")
    const fetch = answer(200, { data: { message: "profile updated" } })
    await portalApi.updateProfile({ display_name: "Ana", email: "ana@example.com" })
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ display_name: "Ana", email: "ana@example.com" })
  })
})

describe("errorMessage", () => {
  it("is the backend's message when it sent one", () => {
    expect(errorMessage(new ApiError(409, "Conflict", { error: { message: "already subscribed" } }), "x")).toBe(
      "already subscribed",
    )
  })
  it("is the fallback otherwise", () => {
    expect(errorMessage(new ApiError(500, "Internal Server Error"), "failed")).toBe("failed")
    expect(errorMessage(new Error("network"), "failed")).toBe("failed")
  })
})
