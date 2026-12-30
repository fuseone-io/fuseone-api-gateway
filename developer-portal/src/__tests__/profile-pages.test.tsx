// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "./intl"
import { afterEach, describe, expect, it, vi } from "vitest"
import SettingsPage from "@/app/(dashboard)/settings/page"
import DashboardPage from "@/app/(dashboard)/dashboard/page"
import SubscriptionsPage from "@/app/(dashboard)/subscriptions/page"
import { portalApi, type DeveloperProfile, type PortalSubscription } from "@/lib/api-client"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, portalApi: { updateProfile: vi.fn(), listMySubscriptions: vi.fn() } }
})
const profile: DeveloperProfile = {
  id: "u1",
  username: "ana",
  email: "ana@example.com",
  display_name: "Ana Souza",
  active_subscriptions: 2,
  total_api_keys: 1,
  created_at: "2026-12-29T10:00:00Z",
}
const store = {
  user: { id: "u1", username: "ana", email: "ana@example.com", full_name: "Ana Souza", role: "developer" },
  profile,
  fetchProfile: vi.fn().mockResolvedValue(undefined),
}
vi.mock("@/stores/auth-store", () => ({ useAuthStore: () => store }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe("settings", () => {
  it("blocks saves until a fresh profile has loaded", async () => {
    store.fetchProfile.mockReturnValueOnce(new Promise(() => {}))
    render(<SettingsPage />)
    expect(screen.getByRole("button", { name: /Save/ })).toBeDisabled()
    expect(screen.getByLabelText("Full Name")).toBeDisabled()
  })

  it("does not claim to clear a field the backend ignores when empty", async () => {
    render(<SettingsPage />)
    const name = await screen.findByDisplayValue("Ana Souza")
    fireEvent.change(name, { target: { value: "  " } })
    expect(screen.getByRole("button", { name: /Save/ })).toBeDisabled()
    fireEvent.change(name, { target: { value: "Ana" } })
    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "" } })
    expect(screen.getByRole("button", { name: /Save/ })).toBeDisabled()
  })

  it("saves the display name and email the backend keeps", async () => {
    vi.mocked(portalApi.updateProfile).mockResolvedValue(undefined as never)
    render(<SettingsPage />)
    const name = (await screen.findByDisplayValue("Ana Souza")) as HTMLInputElement
    fireEvent.change(name, { target: { value: "Ana S." } })
    fireEvent.click(screen.getByRole("button", { name: /Save/ }))
    await waitFor(() =>
      expect(portalApi.updateProfile).toHaveBeenCalledWith({ display_name: "Ana S.", email: "ana@example.com" }),
    )
    expect(screen.queryByLabelText(/Company/)).toBeNull()
  })
})

describe("dashboard", () => {
  it("counts the active subscriptions and the keys issued", async () => {
    render(<DashboardPage />)
    await waitFor(() => expect(screen.getByTestId("active-subscriptions").textContent).toBe("2"))
    expect(screen.getByTestId("api-keys").textContent).toBe("1")
  })
})

describe("subscriptions", () => {
  it("distinguishes a load failure from having no subscriptions", async () => {
    vi.mocked(portalApi.listMySubscriptions).mockRejectedValueOnce(new Error("offline"))
    render(<SubscriptionsPage />)
    expect(await screen.findByRole("alert")).toBeTruthy()
    expect(screen.queryByText("No subscriptions yet")).toBeNull()
  })

  it("links each subscription to its API and to its key", async () => {
    const sub: PortalSubscription = {
      id: "s1",
      consumer_username: "dev-s1",
      api_definition_id: "a1",
      plan_id: "gold",
      origin: "portal",
      status: "active",
      api_name: "Orders",
      plan_name: "gold",
      has_key: false,
      requested_at: "2026-12-29T10:00:00Z",
      created_at: "2026-12-29T10:00:00Z",
      updated_at: "2026-12-29T10:00:00Z",
    }
    vi.mocked(portalApi.listMySubscriptions).mockResolvedValue({ subscriptions: [sub, { ...sub, id: "s2", api_name: "Billing", status: "revoked" }] })
    render(<SubscriptionsPage />)
    expect(await screen.findByText("Orders")).toBeTruthy()
    expect(screen.getByRole("link", { name: "Open Orders" }).getAttribute("href")).toBe("/apis/a1")
    expect(screen.getByRole("link", { name: "Generate the key" }).getAttribute("href")).toBe("/keys")
    expect(screen.getByText("Revoked")).toBeTruthy()
  })

  it("speaks Portuguese and dates each request in Portuguese", async () => {
    const sub: PortalSubscription = {
      id: "s1", consumer_username: "dev-s1", api_definition_id: "a1", plan_id: "gold", origin: "portal",
      status: "suspended", api_name: "Orders", plan_name: "gold", has_key: true,
      requested_at: "2026-12-29T10:00:00Z", created_at: "2026-12-29T10:00:00Z", updated_at: "2026-12-29T10:00:00Z",
    }
    vi.mocked(portalApi.listMySubscriptions).mockResolvedValue({ subscriptions: [sub] })
    render(<SubscriptionsPage />, { locale: "pt-BR" })
    expect(await screen.findByRole("heading", { name: "Minhas assinaturas" })).toBeTruthy()
    expect(screen.getByText("Suspensa")).toBeTruthy()
    expect(screen.getByText("Plano: gold")).toBeTruthy()
    expect(screen.getByText("29 de dez. de 2026")).toBeTruthy()
    expect(screen.getByRole("link", { name: "Abrir Orders" })).toBeTruthy()
  })
})
