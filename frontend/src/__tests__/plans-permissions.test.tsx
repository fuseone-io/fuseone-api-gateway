// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import RolesContent from "@/app/(dashboard)/settings/roles/page"
import { api } from "@/lib/api-client"
import { PERMISSION_GROUPS, selectPermission, clearPermission } from "@/lib/permissions"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { Role } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { listRoles: vi.fn(), updateRole: vi.fn(), createRole: vi.fn(), deleteRole: vi.fn() } }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const known = PERMISSION_GROUPS.flatMap((g) => g.permissions)
const sorted = (p: string[]) => [...p].sort()

describe("console: the plans permissions", () => {
  it("offers each permission the plans API checks", () => {
    expect(known).toEqual(
      expect.arrayContaining([
        "plans:read",
        "plans:write",
        "applications:read",
        "applications:write",
        "plan_subscriptions:read",
        "plan_subscriptions:write",
        "plan_keys:write",
        "plan_open_access:write",
        "plan_activation:write",
      ]),
    )
  })

  it("selects what an action is of no use without", () => {
    expect(sorted(selectPermission([], "plans:write"))).toEqual(["plans:read", "plans:write"])
    expect(sorted(selectPermission([], "plan_keys:write"))).toEqual(["plan_keys:write", "plan_subscriptions:read"])
    expect(sorted(selectPermission([], "plan_subscriptions:write"))).toEqual(
      ["plan_subscriptions:read", "plan_subscriptions:write"],
    )
    expect(sorted(selectPermission([], "plan_open_access:write"))).toEqual(
      ["plan_open_access:write", "plans:read", "plans:write"],
    )
    expect(selectPermission([], "plan_activation:write")).toEqual(
      expect.arrayContaining(["plan_activation:write", "apis:write"]),
    )
  })

  it("clears what depends on a cleared permission", () => {
    expect(clearPermission(["plans:read", "plans:write", "plan_open_access:write"], "plans:write")).toEqual(["plans:read"])
    expect(clearPermission(["plan_subscriptions:read", "plan_keys:write"], "plan_subscriptions:read")).toEqual([])
  })

  it("explains open access and activation", async () => {
    const role = { id: "r1", name: "plans-team", description: "", permissions: ["dashboard:read"], is_system: false }
    vi.mocked(api.listRoles).mockResolvedValue([role as unknown as Role])
    render(<RolesContent />)
    const row = (await screen.findByText("plans-team")).closest("tr") as HTMLElement
    await act(async () => { fireEvent.click(within(row).getAllByRole("button")[0]) })
    await waitFor(() => expect(screen.getByText("planOpenAccessNote")).toBeTruthy())
    expect(screen.getByText("planActivationNote")).toBeTruthy()
    expect(screen.getByText("consumersLegacy")).toBeTruthy()
  })

  it("has the labels and notes in both languages", () => {
    const keys = PERMISSION_GROUPS.flatMap((g) => [g.label, g.note, ...Object.values(g.actionLabels ?? {})])
      .filter((k): k is string => !!k)
    for (const messages of [en, ptBR]) {
      const roles = messages.settings.roles as Record<string, unknown>
      for (const k of keys) expect(typeof roles[k], k).toBe("string")
    }
  })
})
