// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { PERMISSION_GROUPS, clearPermission, otherPermissions, selectPermission } from "@/lib/permissions"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

describe("service account permissions in the catalog", () => {
  const group = PERMISSION_GROUPS.find((g) => g.permissions.includes("service_accounts:read"))

  it("have a group of their own, read and write", () => {
    expect(group?.permissions).toEqual(["service_accounts:read", "service_accounts:write"])
    expect(otherPermissions(["service_accounts:read", "service_accounts:write"])).toEqual([])
  })

  it("are independent of each other and of users", () => {
    expect(selectPermission([], "service_accounts:write")).toEqual(["service_accounts:write"])
    expect(selectPermission([], "service_accounts:read")).toEqual(["service_accounts:read"])
    expect(clearPermission(["service_accounts:read", "service_accounts:write"], "service_accounts:read")).toEqual(["service_accounts:write"])
    expect(selectPermission([], "users:write")).not.toContain("service_accounts:write")
  })

  it("are labelled and explained in both languages", () => {
    for (const messages of [en, ptBR]) {
      const roles = (messages as unknown as { settings: { roles: Record<string, string> } }).settings.roles
      expect(group?.label && roles[group.label]).toBeTruthy()
      expect(group?.note && roles[group.note]).toBeTruthy()
    }
  })
})
