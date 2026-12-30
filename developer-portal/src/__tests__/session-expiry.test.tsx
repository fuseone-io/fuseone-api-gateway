// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor, within } from "./intl"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import DashboardLayout from "@/app/(dashboard)/layout"
import KeysPage from "@/app/(dashboard)/keys/page"
import { useAuthStore } from "@/stores/auth-store"

vi.hoisted(() => {
  const saved = new Map<string, string>()
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => saved.get(k) ?? null,
    setItem: (k: string, v: string) => void saved.set(k, v),
    removeItem: (k: string) => void saved.delete(k),
  })
})
const router = { push: vi.fn(), replace: vi.fn() }
vi.mock("next/navigation", () => ({ useRouter: () => router, usePathname: () => "/keys" }))

const user = { id: "u1", username: "ana", email: "ana@example.test", full_name: "Ana", role: "custom" }
function signIn(token: string) {
  useAuthStore.getState().setAuth({ token, refresh_token: "refresh", user })
}
function response(status: number, body: unknown) {
  return new Response(JSON.stringify(body), { status })
}
const profile = { ...user, display_name: "Ana" }
const subscription = { id: "one", api_name: "Orders", status: "active", has_key: false }
const expired = () => Promise.resolve(response(401, { error: { code: "UNAUTHORIZED" } }))
const forbidden = () => Promise.resolve(response(403, { error: { code: "FORBIDDEN" } }))
const originalFetch = globalThis.fetch
beforeEach(() => signIn("initial"))
afterEach(() => {
  cleanup()
  useAuthStore.getState().logout()
  globalThis.fetch = originalFetch
  vi.clearAllMocks()
})

describe("portal session transitions", () => {
  it("returns home once after intentional sign-out from the denied screen", async () => {
    globalThis.fetch = forbidden
    render(<DashboardLayout><p>private</p></DashboardLayout>)
    fireEvent.click(await screen.findByRole("button", { name: "Sign Out" }))
    await waitFor(() => expect(screen.queryByRole("heading")).toBeNull())
    expect(useAuthStore.getState().isAuthenticated).toBe(false)
    expect(router.push.mock.calls).toEqual([["/"]])
    expect(router.replace).not.toHaveBeenCalled()
  })

  it.each(["list", "issue"])("returns to login if the session expires during %s", async action => {
    globalThis.fetch = async url => {
      if (String(url).endsWith("/my/profile")) return response(200, { data: profile })
      if (String(url).endsWith("/my/subscriptions") && action === "issue")
        return response(200, { data: [subscription] })
      return expired()
    }
    render(<DashboardLayout><KeysPage /></DashboardLayout>)
    if (action === "issue") {
      fireEvent.click(await screen.findByRole("button", { name: "Generate key" }))
      fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Generate key" }))
    }
    await waitFor(() => expect(useAuthStore.getState().isAuthenticated).toBe(false))
    expect(router.push).toHaveBeenCalledWith("/login?returnUrl=%2Fkeys")
  })

  it("ignores an earlier session's successful profile read even for the same user", async () => {
    let complete!: (r: Response) => void
    globalThis.fetch = () => new Promise<Response>(resolve => { complete = resolve })
    const first = useAuthStore.getState().fetchProfile().catch(() => undefined)
    signIn("new")
    globalThis.fetch = forbidden
    await expect(useAuthStore.getState().fetchProfile()).rejects.toMatchObject({ status: 403 })
    complete(response(200, { data: profile }))
    await first
    expect(useAuthStore.getState()).toMatchObject({ token: "new", portalAccess: "denied", profile: null })
  })

  it("does not sign out a new session on a late 401 from the previous one", async () => {
    let complete!: (r: Response) => void
    globalThis.fetch = () => new Promise<Response>(resolve => { complete = resolve })
    const first = useAuthStore.getState().fetchProfile().catch(() => undefined)
    signIn("new")
    complete(await expired())
    await first
    expect(useAuthStore.getState().token).toBe("new")
  })
})
