// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest"
import { api, ApiError, isConflict } from "@/lib/api-client"

describe("API errors", () => {
  afterEach(() => vi.unstubAllGlobals())

  it("carry the status and code of the answer", async () => {
    vi.stubGlobal("localStorage", { getItem: () => null, setItem: () => {}, removeItem: () => {} })
    const fetch = vi.fn().mockResolvedValue(
      new Response(JSON.stringify({ error: { code: "CONFLICT", message: "a vault secret manager named prod exists" } }), {
        status: 409,
      }),
    )
    vi.stubGlobal("fetch", fetch)
    const err = await api.createSecretManager("vault", "prod", { desc: "", config: {} }).catch((e) => e)
    expect(fetch).toHaveBeenCalledWith(
      expect.stringContaining("/api/secret-managers/vault/prod"),
      expect.objectContaining({ method: "POST" }),
    )
    expect(err).toBeInstanceOf(ApiError)
    expect(err).toBeInstanceOf(Error)
    expect(err).toMatchObject({ status: 409, code: "CONFLICT", message: "a vault secret manager named prod exists" })
    expect(isConflict(err)).toBe(true)
    expect(isConflict(new Error("x"))).toBe(false)
  })
})
