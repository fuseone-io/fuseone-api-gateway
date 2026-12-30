// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import OAuthCallbackPage from "@/app/(auth)/login/oauth/callback/page"
import { LoginForm } from "@/components/login-form"
import { api } from "@/lib/api-client"

const push = vi.fn()
let search = new URLSearchParams()

vi.mock("@/lib/api-client", () => ({
  api: { oauthCallback: vi.fn(), oauthAuthorize: vi.fn(), listEnabledOAuthProviders: vi.fn(), login: vi.fn() },
}))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push }),
  useSearchParams: () => search,
}))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const redirect = `${window.location.origin}/login/oauth/callback`

function started(values: Record<string, string>) {
  for (const [k, v] of Object.entries(values)) sessionStorage.setItem(k, v)
}

beforeEach(() => {
  sessionStorage.clear()
  search = new URLSearchParams()
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

describe("OAuth callback", () => {
  it("completes the attempt this browser started, once", async () => {
    started({ oauth_provider: "oidc", oauth_state: "s1", oauth_binding: "b1" })
    search = new URLSearchParams({ code: "c1", state: "s1" })
    vi.mocked(api.oauthCallback).mockResolvedValue({} as never)
    render(<OAuthCallbackPage />)
    await waitFor(() => expect(push).toHaveBeenCalledWith("/dashboard"))
    expect(api.oauthCallback).toHaveBeenCalledTimes(1)
    expect(api.oauthCallback).toHaveBeenCalledWith("oidc", "c1", "s1", "b1", redirect)
    // The attempt is spent in this browser too.
    expect(sessionStorage.length).toBe(0)
  })

  for (const [name, saved, state] of [
    ["no attempt was started here", {}, "s1"],
    ["the attempt has no saved state", { oauth_provider: "oidc", oauth_binding: "b1" }, "s1"],
    ["the attempt has no binding", { oauth_provider: "oidc", oauth_state: "s1" }, "s1"],
    ["the state differs", { oauth_provider: "oidc", oauth_state: "s1", oauth_binding: "b1" }, "other"],
    ["the state is missing", { oauth_provider: "oidc", oauth_state: "s1", oauth_binding: "b1" }, ""],
  ] as const) {
    it(`does not complete when ${name}`, async () => {
      started(saved)
      search = new URLSearchParams({ code: "c1", ...(state ? { state } : {}) })
      render(<OAuthCallbackPage />)
      expect(await screen.findByText("Authentication Failed")).toBeTruthy()
      expect(api.oauthCallback).not.toHaveBeenCalled()
      expect(sessionStorage.length).toBe(0)
    })
  }

  it("does not show what the provider wrote in the return address", async () => {
    started({ oauth_provider: "oidc", oauth_state: "s1", oauth_binding: "b1" })
    search = new URLSearchParams({ error: "access_denied", error_description: "PROVIDER-WROTE-THIS", state: "s1" })
    render(<OAuthCallbackPage />)
    expect(await screen.findByText("The sign-in was not completed. Please try again.")).toBeTruthy()
    expect(document.body.textContent).not.toContain("PROVIDER-WROTE-THIS")
    expect(document.body.textContent).not.toContain("access_denied")
    expect(api.oauthCallback).not.toHaveBeenCalled()
    expect(sessionStorage.length).toBe(0)
  })
})

describe("OAuth sign-in start", () => {
  it("keeps the state and the binding of the started attempt in this tab", async () => {
    vi.mocked(api.listEnabledOAuthProviders).mockResolvedValue([{ provider: "oidc", display_name: "IdP" }])
    vi.mocked(api.oauthAuthorize).mockResolvedValue({ url: "#provider", state: "s1", binding: "b1" })
    render(<LoginForm />)
    fireEvent.click(await screen.findByRole("button", { name: /IdP/ }))
    await waitFor(() => expect(sessionStorage.getItem("oauth_binding")).toBe("b1"))
    expect(api.oauthAuthorize).toHaveBeenCalledWith("oidc", redirect)
    expect(sessionStorage.getItem("oauth_state")).toBe("s1")
    expect(sessionStorage.getItem("oauth_provider")).toBe("oidc")
  })
})
