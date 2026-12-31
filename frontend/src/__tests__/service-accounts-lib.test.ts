// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { ApiError } from "@/lib/api-client"
import {
  SERVICE_ACCOUNT_DESCRIPTION_MAX,
  SERVICE_ACCOUNT_DISPLAY_NAME_MAX,
  SERVICE_ACCOUNT_USERNAME_MAX,
  SERVICE_TOKEN_REFUSED,
  accountChanges,
  accountErrorKey,
  liveTokens,
  serviceTokenPermissions,
  tooLong,
} from "@/lib/service-accounts"
import type { ServiceAccount } from "@/types/service-account"
import type { ApiToken } from "@/types/api-token"

const account: ServiceAccount = {
  id: "sa1",
  username: "terrakube",
  display_name: "Terrakube",
  description: "pipelines",
  role_id: "r1",
  role_name: "automation",
  role_permissions: ["routes:read", "routes:write"],
  status: "active",
  created_at: "2026-12-31T12:00:00Z",
  updated_at: "2026-12-31T12:00:00Z",
}
const draft = { display_name: "Terrakube", description: "pipelines", role_id: "r1" }

describe("service account changes", () => {
  it("are nothing when nothing changed, spaces around included", () => {
    expect(accountChanges(account, draft)).toBeNull()
    expect(accountChanges(account, { ...draft, display_name: "  Terrakube " })).toBeNull()
  })

  it("carry only the fields that changed", () => {
    expect(accountChanges(account, { ...draft, description: " prod " })).toEqual({ description: "prod" })
    expect(accountChanges(account, { ...draft, display_name: "CI" })).toEqual({ display_name: "CI" })
    expect(accountChanges(account, { ...draft, role_id: "r2" })).toEqual({ role_id: "r2" })
  })

  it("clear the description when asked", () => {
    expect(accountChanges(account, { ...draft, description: "  " })).toEqual({ description: "" })
  })
})

describe("service account tokens", () => {
  it("offer what the issuer and the account's role share, never what manages accounts", () => {
    expect(serviceTokenPermissions(["routes:read", "users:read"], account.role_permissions)).toEqual(["routes:read"])
    const all = serviceTokenPermissions(["*"], ["*"])
    for (const refused of SERVICE_TOKEN_REFUSED) expect(all).not.toContain(refused)
    expect(all).toContain("routes:write")
    expect(SERVICE_TOKEN_REFUSED).toEqual(["*", "users:write", "service_accounts:write"])
  })

  it("count those still in force", () => {
    const t = (status: ApiToken["status"]) => ({ status }) as ApiToken
    expect(liveTokens([t("active"), t("revoked"), t("expired"), t("active")])).toBe(2)
  })
})

describe("service account fields", () => {
  it("follow the server's limits, counted as it counts", () => {
    expect([SERVICE_ACCOUNT_USERNAME_MAX, SERVICE_ACCOUNT_DISPLAY_NAME_MAX, SERVICE_ACCOUNT_DESCRIPTION_MAX]).toEqual([100, 255, 500])
    expect(tooLong(" " + "🍋".repeat(100) + " ", 100)).toBe(false)
    expect(tooLong("🍋".repeat(101), 100)).toBe(true)
  })
})

describe("service account refusals", () => {
  it.each([
    ["SERVICE_ACCOUNT_SUSPENDED", "errors.suspended"],
    ["SERVICE_ACCOUNT_RETIRED", "errors.retired"],
    ["TOKENS_ACTIVE", "errors.tokensActive"],
    ["USERNAME_TAKEN", "errors.usernameTaken"],
    ["FORBIDDEN", "errors.forbidden"],
    ["NOT_FOUND", "errors.notFound"],
  ])("name %s", (code, key) => {
    expect(accountErrorKey(new ApiError("x", 409, code))).toBe(key)
  })

  it("leave the rest to the caller", () => {
    expect(accountErrorKey(new ApiError("x", 400, "BAD_REQUEST"))).toBeNull()
    expect(accountErrorKey(new Error("x"))).toBeNull()
  })
})
