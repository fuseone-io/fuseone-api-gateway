// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { api } from "@/lib/api-client"

const callback = "https://console.example.test/login/oauth/callback"

function refuse(message: string) {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(
    JSON.stringify({ error: { code: "UNAUTHORIZED", message } }), { status: 401 },
  )))
}

describe("authentication responses in the console client", () => {
  beforeEach(() => {
    const saved = new Map([["access_token", "fixture"], ["refresh_token", "fixture-refresh"]])
    vi.stubGlobal("localStorage", {
      getItem: (key: string) => saved.get(key) ?? null,
      removeItem: (key: string) => saved.delete(key),
    })
  })

  afterEach(() => vi.unstubAllGlobals())

  it("keeps a signed-in session when the provider link confirmation fails", async () => {
    refuse("invalid credentials")
    await expect(api.oauthLink("oidc", callback, "fixture")).rejects.toThrow("invalid credentials")
    expect(localStorage.getItem("access_token")).toBe("fixture")
    expect(localStorage.getItem("refresh_token")).toBe("fixture-refresh")
  })

  it("shows the second factor step to a password user", async () => {
    refuse("totp_required")
    await expect(api.login("ana", "fixture")).rejects.toThrow("totp_required")
  })

  it("does not discard the current session on a refused callback", async () => {
    refuse("this identity is already linked to another account")
    await expect(api.oauthCallback("oidc", "c", "s", "b", callback)).rejects.toMatchObject({ status: 401 })
    expect(localStorage.getItem("access_token")).toBe("fixture")
  })

  it("still signs out on a rejected session token at the protected link route", async () => {
    refuse("Invalid or expired token")
    await expect(api.oauthLink("oidc", callback, "fixture")).rejects.toThrow("Unauthorized")
    expect(localStorage.getItem("access_token")).toBeNull()
    expect(localStorage.getItem("refresh_token")).toBeNull()
  })
})
