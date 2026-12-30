// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "./intl"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import DashboardLayout from "@/app/(dashboard)/layout"
import { ApiError } from "@/lib/api-client"

const push = vi.fn()
vi.mock("next/navigation", () => ({ useRouter: () => ({ push }), usePathname: () => "/keys" }))
const auth = {
  isAuthenticated: true,
  user: { id: "u1", username: "ana", email: "ana@example.com", full_name: "Ana", role: "viewer" },
  portalAccess: "unknown" as "unknown" | "granted" | "denied",
  logout: vi.fn(),
  fetchProfile: vi.fn(),
}
vi.mock("@/stores/auth-store", () => ({ useAuthStore: () => auth }))

const forbidden = new ApiError(403, "Forbidden", { error: { code: "FORBIDDEN", message: "Insufficient permissions" } })

beforeEach(() => {
  auth.isAuthenticated = true
  auth.portalAccess = "unknown"
})
afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

function page() {
  return render(
    <DashboardLayout>
      <p>page content</p>
    </DashboardLayout>,
  )
}

describe("the developer's area", () => {
  it("checks the account's access before showing a page", async () => {
    auth.fetchProfile.mockReturnValue(new Promise(() => {}))
    page()
    await waitFor(() => expect(auth.fetchProfile).toHaveBeenCalledTimes(1))
    expect(screen.queryByText("page content")).toBeNull()
  })

  it("shows the page to an account with portal access", async () => {
    auth.fetchProfile.mockImplementation(async () => {
      auth.portalAccess = "granted"
    })
    page()
    expect(await screen.findByText("page content")).toBeTruthy()
  })

  it("tells a signed-in account without portal access, instead of the page", async () => {
    auth.portalAccess = "denied"
    auth.fetchProfile.mockRejectedValue(forbidden)
    page()
    expect(await screen.findByRole("heading", { name: "This account has no access to the developer portal" })).toBeTruthy()
    expect(screen.queryByText("page content")).toBeNull()
    expect(screen.getByRole("link", { name: "Browse APIs" }).getAttribute("href")).toBe("/apis")
    fireEvent.click(screen.getByRole("button", { name: "Sign Out" }))
    expect(auth.logout).toHaveBeenCalled()
    expect(push).toHaveBeenCalledWith("/")
  })

  it("says it in Portuguese", async () => {
    auth.portalAccess = "denied"
    auth.fetchProfile.mockRejectedValue(forbidden)
    render(
      <DashboardLayout>
        <p>page content</p>
      </DashboardLayout>,
      { locale: "pt-BR" },
    )
    expect(await screen.findByRole("heading", { name: "Esta conta não tem acesso ao portal do desenvolvedor" })).toBeTruthy()
  })

  it("signs out an expired session, which then asks to sign in again", async () => {
    auth.fetchProfile.mockRejectedValue(new ApiError(401, "Unauthorized", { error: { code: "UNAUTHORIZED" } }))
    page()
    await waitFor(() => expect(auth.logout).toHaveBeenCalled())
    expect(screen.queryByRole("heading", { name: /no access/ })).toBeNull()
  })

  it("leaves other failures to the page, which reports them", async () => {
    auth.fetchProfile.mockRejectedValue(new ApiError(500, "Internal Server Error"))
    page()
    expect(await screen.findByText("page content")).toBeTruthy()
    expect(auth.logout).not.toHaveBeenCalled()
  })
})
