// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import {
  API_TOKEN_DEFAULT_EXPIRY_DAYS,
  API_TOKEN_EXPIRY_DAYS,
  expiresAt,
  grantablePermissions,
  holds,
  permissionsByResource,
} from "@/lib/api-tokens"

describe("API token permissions", () => {
  it("holds a permission listed or under the wildcard", () => {
    expect(holds(["routes:read"], "routes:read")).toBe(true)
    expect(holds(["routes:read"], "routes:write")).toBe(false)
    expect(holds(["*"], "routes:write")).toBe(true)
    expect(holds([], "routes:read")).toBe(false)
  })

  it("offers only what both the issuer and the owner hold", () => {
    const g = grantablePermissions(["routes:read", "routes:write", "users:read"], ["routes:read", "ssl:read"])
    expect(g).toEqual({ wildcard: false, permissions: ["routes:read"] })
  })

  it("offers the wildcard only when both hold it", () => {
    // The server refuses * for an owner whose role lists permissions.
    expect(grantablePermissions(["*"], ["routes:read"])).toEqual({ wildcard: false, permissions: ["routes:read"] })
    expect(grantablePermissions(["routes:read"], ["*"])).toEqual({ wildcard: false, permissions: ["routes:read"] })
    const both = grantablePermissions(["*"], ["*"])
    expect(both.wildcard).toBe(true)
    // The catalog's permissions, bundled ones included, can still be picked one by one.
    expect(both.permissions).toEqual(expect.arrayContaining(["apis:read", "routes:read", "users:write", "audit:read"]))
    expect(both.permissions).not.toContain("*")
  })

  it("leaves out what the server would refuse as malformed, and sorts", () => {
    const g = grantablePermissions(["Routes:Read", "routes:write", "x", "ai_metrics:read"], ["*"])
    expect(g.permissions).toEqual(["ai_metrics:read", "routes:write"])
  })

  it("groups permissions by resource, in order", () => {
    expect(permissionsByResource(["users:read", "routes:write", "routes:read"])).toEqual([
      ["routes", ["routes:read", "routes:write"]],
      ["users", ["users:read"]],
    ])
  })
})

describe("API token expiry", () => {
  it("offers lifetimes the server accepts despite a clock a few hours off", () => {
    // The server takes at most 366 days from its own clock.
    expect(API_TOKEN_EXPIRY_DAYS.length).toBeGreaterThan(1)
    expect(Math.max(...API_TOKEN_EXPIRY_DAYS)).toBeLessThanOrEqual(365)
    expect(Math.min(...API_TOKEN_EXPIRY_DAYS)).toBeGreaterThanOrEqual(1)
    expect(API_TOKEN_EXPIRY_DAYS).toContain(API_TOKEN_DEFAULT_EXPIRY_DAYS)
  })

  it("is days from now, in UTC", () => {
    const now = new Date("2026-12-30T12:00:00.000Z")
    expect(expiresAt(30, now)).toBe("2027-01-29T12:00:00.000Z")
  })
})
