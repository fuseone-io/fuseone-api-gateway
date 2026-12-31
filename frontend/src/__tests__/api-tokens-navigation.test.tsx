// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import SettingsPage from "@/app/(dashboard)/settings/page"
import UsersContent from "@/app/(dashboard)/settings/users/page"
import { api } from "@/lib/api-client"
import type { Role, User } from "@/types/auth"

const nav = vi.hoisted(() => ({ params: new URLSearchParams(), replace: vi.fn() }))
vi.mock("next/navigation", () => ({
  useSearchParams: () => nav.params,
  useRouter: () => ({ replace: nav.replace, push: vi.fn() }),
}))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { me: vi.fn(), listUsers: vi.fn(), listRoles: vi.fn() } }
})
// The other sections are not under test.
vi.mock("@/app/(dashboard)/settings/notifications/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/environments/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/roles/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/general/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/connection/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/oauth/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/tracing/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/backup/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/profile/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/ai-providers/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/geoip/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/api-tokens/page", () => ({ default: () => null }))
vi.mock("@/app/(dashboard)/settings/service-accounts/page", () => ({ default: () => null }))

beforeEach(() => {
  nav.params = new URLSearchParams()
  nav.replace.mockReset()
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

describe("API tokens in settings", () => {
  it("have a section of their own", async () => {
    nav.params = new URLSearchParams("tab=api-tokens")
    render(<SettingsPage />)
    expect(await screen.findByRole("tab", { name: "tabs.apiTokens" })).toHaveAttribute("data-state", "active")
  })

  it("leave the owner behind when another section is opened", async () => {
    nav.params = new URLSearchParams("tab=api-tokens&owner=u2")
    render(<SettingsPage />)
    const general = await screen.findByRole("tab", { name: "tabs.general" })
    await act(async () => { fireEvent.mouseDown(general, { button: 0 }) })
    expect(nav.replace).toHaveBeenCalledWith("/settings", { scroll: false })
  })

  it("sit next to service accounts, which keep the account they show to themselves", async () => {
    nav.params = new URLSearchParams("tab=service-accounts&account=s1")
    render(<SettingsPage />)
    expect(await screen.findByRole("tab", { name: "tabs.serviceAccounts" })).toHaveAttribute("data-state", "active")
    const tokens = screen.getByRole("tab", { name: "tabs.apiTokens" })
    await act(async () => { fireEvent.mouseDown(tokens, { button: 0 }) })
    expect(nav.replace).toHaveBeenCalledWith("/settings?tab=api-tokens", { scroll: false })
  })

  it("are a step away from each user", async () => {
    vi.mocked(api.me).mockResolvedValue({ id: "me" } as User)
    vi.mocked(api.listRoles).mockResolvedValue([{ id: "r1", name: "automation" } as Role])
    vi.mocked(api.listUsers).mockResolvedValue({
      data: [{ id: "u 2", username: "ci-bot", display_name: "CI", role_id: "r1", role_name: "automation",
        is_active: true, totp_enabled: false, created_at: "", updated_at: "" } as User],
      total: 1,
    })
    render(<UsersContent />)
    const link = await screen.findByRole("link", { name: "apiTokens" })
    expect(link).toHaveAttribute("href", "/settings?tab=api-tokens&owner=u%202")
  })
})
