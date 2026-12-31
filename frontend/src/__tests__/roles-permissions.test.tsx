// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import RolesContent from "@/app/(dashboard)/settings/roles/page"
import { api } from "@/lib/api-client"
import { PERMISSION_GROUPS } from "@/lib/permissions"
import type { Role } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { listRoles: vi.fn(), updateRole: vi.fn(), createRole: vi.fn(), deleteRole: vi.fn() } }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))

const role = (permissions: string[]): Role =>
  ({ id: "r9", name: "partners", description: "", permissions, is_system: false }) as unknown as Role

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const known = PERMISSION_GROUPS.flatMap((g) => g.permissions)

async function edit(permissions: string[]) {
  vi.mocked(api.listRoles).mockResolvedValue([role(permissions)])
  vi.mocked(api.updateRole).mockResolvedValue(role(permissions))
  render(<RolesContent />)
  const row = (await screen.findByText("partners")).closest("tr") as HTMLElement
  await act(async () => { fireEvent.click(within(row).getAllByRole("button")[0]) })
  await screen.findByText("selectAll")
}
const click = async (name: string) => {
  await act(async () => { fireEvent.click(screen.getByRole("button", { name })) })
}
const box = (perm: string) => {
  const el = document.getElementById(`perm-${perm}`)
  if (!el) throw new Error(`no checkbox for ${perm}`)
  return el
}
const checked = (perm: string) => box(perm).getAttribute("data-state") === "checked"
async function saved(): Promise<string[]> {
  await click("saveChanges")
  await waitFor(() => expect(api.updateRole).toHaveBeenCalledTimes(1))
  return [...vi.mocked(api.updateRole).mock.calls[0][1].permissions].sort()
}

describe("console: the permission catalog", () => {
  it("offers the developer portal's permissions", () => {
    expect(known).toEqual(expect.arrayContaining(["portal:read", "portal:subscribe"]))
  })

  it("explains that subscribing needs read", async () => {
    await edit(["dashboard:read"])
    expect(screen.getByText("portalSubscribeNeedsRead")).toBeTruthy()
  })

  it("selects read with subscribe", async () => {
    await edit(["dashboard:read"])
    await act(async () => { fireEvent.click(box("portal:subscribe")) })
    expect(checked("portal:subscribe") && checked("portal:read")).toBe(true)
    expect(await saved()).toEqual(["dashboard:read", "portal:read", "portal:subscribe"])
  })

  it("clears subscribe with read", async () => {
    await edit(["dashboard:read", "portal:read", "portal:subscribe"])
    await act(async () => { fireEvent.click(box("portal:read")) })
    expect(checked("portal:read") || checked("portal:subscribe")).toBe(false)
    expect(await saved()).toEqual(["dashboard:read"])
  })
})

describe("console: a role's permissions the catalog does not offer", () => {
  const unknown = ["reports:export", "routes:write"]

  it("are shown, and kept by an edit", async () => {
    await edit(["dashboard:read", ...unknown])
    for (const p of unknown) expect(screen.getByText(p)).toBeTruthy()
    await act(async () => { fireEvent.click(box("audit:read")) })
    expect(await saved()).toEqual(["audit:read", "dashboard:read", ...unknown].sort())
  })

  it("are kept by select all", async () => {
    await edit(["dashboard:read", ...unknown])
    await click("selectAll")
    const got = await saved()
    expect(got).toEqual(expect.arrayContaining([...known, ...unknown]))
  })

  it("are kept by clear", async () => {
    await edit(["dashboard:read", ...unknown])
    await click("clear")
    expect(await saved()).toEqual([...unknown].sort())
  })

  it("keep what an API permission bundles only while it is selected", async () => {
    await edit(["apis:read", "routes:read", "services:read", "upstreams:read"])
    expect(screen.queryByText("routes:read")).toBeNull()
    await act(async () => { fireEvent.click(box("apis:read")) })
    await act(async () => { fireEvent.click(box("dashboard:read")) })
    expect(await saved()).toEqual(["dashboard:read"])
  })
})
