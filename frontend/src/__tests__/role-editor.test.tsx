// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"
import { afterEach, expect, it, vi } from "vitest"
import RolesContent from "@/app/(dashboard)/settings/roles/page"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import { api } from "@/lib/api-client"
import type { Role } from "@/types/auth"

vi.mock("@/lib/api-client", () => ({
  api: { listRoles: vi.fn(), updateRole: vi.fn(), createRole: vi.fn() },
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

async function openRole(permissions: string[] | null, locale: "en" | "pt-BR" = "en") {
  const messages = locale === "en" ? en : ptBR
  const role: Role = {
    id: "r1", name: "partners", permissions: permissions ?? [], description: "",
    is_system: false, created_at: "", updated_at: "",
  }
  vi.mocked(api.listRoles).mockResolvedValue(permissions ? [role] : [])
  vi.mocked(api.updateRole).mockResolvedValue(role)
  vi.mocked(api.createRole).mockResolvedValue(role)
  render(
    <NextIntlClientProvider locale={locale} timeZone="UTC" messages={messages}>
      <RolesContent />
    </NextIntlClientProvider>,
  )
  if (permissions) {
    const row = (await screen.findByText("partners")).closest("tr")!
    fireEvent.click(within(row).getAllByRole("button")[0])
  } else {
    await screen.findByText(messages.settings.roles.noRolesConfigured)
    fireEvent.click(screen.getByRole("button", { name: messages.settings.roles.addRole }))
  }
  const dialog = within(await screen.findByRole("dialog"))
  if (!permissions) fireEvent.change(dialog.getAllByRole("textbox")[0], { target: { value: "partners" } })
  return dialog
}

async function save() {
  fireEvent.click(screen.getByRole("button", { name: en.common.saveChanges }))
  await waitFor(() => expect(api.updateRole).toHaveBeenCalledTimes(1))
  return [...vi.mocked(api.updateRole).mock.calls[0][1].permissions].sort()
}

function toggle(key: string) {
  fireEvent.click(document.getElementById("perm-" + key)!)
}

it("does not fill in a partial API bundle on a description change", async () => {
  const held = ["apis:write", "routes:write", "apis:read", "reports:export"]
  const dialog = await openRole(held)
  fireEvent.change(dialog.getAllByRole("textbox")[1], { target: { value: "Updated" } })
  expect(await save()).toEqual([...held].sort())
})

it("adds just the portal grants to a role with partial API access", async () => {
  await openRole(["apis:write", "services:write"])
  toggle("portal:subscribe")
  expect(await save()).toEqual(["apis:write", "portal:read", "portal:subscribe", "services:write"])
})

it("bundles a new action without completing the other action", async () => {
  await openRole(["apis:write"])
  toggle("apis:read")
  expect(await save()).toEqual(["apis:read", "apis:write", "routes:read", "services:read", "upstreams:read"])
})

it("keeps standalone permissions across select all followed by clear", async () => {
  await openRole(["routes:write", "reports:export", "apis:read", "services:read"])
  fireEvent.click(screen.getByRole("button", { name: en.settings.roles.selectAll }))
  fireEvent.click(screen.getByRole("button", { name: en.settings.roles.clear }))
  expect(await save()).toEqual(["reports:export", "routes:write"])
})

it("shows full access even if the wildcard is not the only entry", async () => {
  await openRole(["portal:read", "*"])
  expect(within(screen.getByText("partners").closest("tr")!).getByText(en.settings.roles.fullAccess)).toBeTruthy()
  expect(await save()).toEqual(["*", "portal:read"])
})

it("lets an administrator explicitly replace full access with read access", async () => {
  const dialog = await openRole(["*", "reports:export"])
  fireEvent.click(dialog.getByRole("checkbox", { name: /Full Access/ }))
  fireEvent.click(dialog.getByRole("button", { name: en.settings.roles.selectAll }))
  fireEvent.click(dialog.getByRole("button", { name: en.settings.roles.clear }))
  toggle("portal:read")
  expect(await save()).toEqual(["portal:read", "reports:export"])
})

it("does not silently drop the wildcard on clear", async () => {
  await openRole(["*", "dashboard:read"])
  fireEvent.click(screen.getByRole("button", { name: en.settings.roles.clear }))
  expect(await save()).toEqual(["*"])
})

it("does not silently add read to a legacy subscribe-only role", async () => {
  await openRole(["portal:subscribe"])
  expect(await save()).toEqual(["portal:subscribe"])
})

it.each([
  ["en", "Developer Portal", "Read", "Subscribe", en.settings.roles.createRole],
  ["pt-BR", "Portal do Desenvolvedor", "Ler", "Assinar", ptBR.settings.roles.createRole],
] as const)("creates a role using the localized portal group in %s", async (locale, group, read, subscribe, create) => {
  const dialog = await openRole(null, locale)
  expect(dialog.queryByRole("checkbox", { name: /Full Access|Acesso Total/ })).toBeNull()
  const portal = dialog.getByRole("checkbox", { name: group })
  const action = dialog.getByRole("checkbox", { name: subscribe })
  fireEvent.click(portal)
  expect(action).toBeChecked()
  expect(document.getElementById("perm-portal:read")).toHaveAccessibleName(read)
  expect(document.getElementById("perm-portal:read")).toBeChecked()
  fireEvent.click(portal)
  expect(action).not.toBeChecked()
  expect(document.getElementById("perm-portal:read")).not.toBeChecked()
  fireEvent.click(action)
  fireEvent.click(dialog.getByRole("button", { name: create }))
  await waitFor(() => expect(api.createRole).toHaveBeenCalledTimes(1))
  expect([...vi.mocked(api.createRole).mock.calls[0][0].permissions].sort()).toEqual(["portal:read", "portal:subscribe"])
})
