// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { LinkedSignIn } from "@/components/linked-sign-in"
import { api } from "@/lib/api-client"
import { toast } from "sonner"

vi.mock("@/lib/api-client", () => ({
  api: { listEnabledOAuthProviders: vi.fn(), oauthLink: vi.fn() },
}))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const redirect = `${window.location.origin}/login/oauth/callback`
const assign = vi.fn()

beforeEach(() => {
  sessionStorage.clear()
  vi.stubGlobal("location", { ...window.location, origin: window.location.origin, assign })
  vi.mocked(api.listEnabledOAuthProviders).mockResolvedValue([{ provider: "oidc", display_name: "IdP" }])
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
  vi.unstubAllGlobals()
})

async function open() {
  fireEvent.click(await screen.findByRole("button", { name: /linkProvider/ }))
}

describe("Linked sign-in", () => {
  it("links a provider after the account's password", async () => {
    vi.mocked(api.oauthLink).mockResolvedValue({ url: "https://idp.example.test/authorize", state: "s1", binding: "b1" })
    render(<LinkedSignIn totpEnabled={false} />)
    await open()
    expect(screen.queryByLabelText("linkTotp")).toBeNull()
    const continueButton = screen.getByRole("button", { name: /linkContinue/ }) as HTMLButtonElement
    expect(continueButton.disabled).toBe(true)
    fireEvent.change(screen.getByLabelText("linkPassword"), { target: { value: "secret" } })
    fireEvent.click(continueButton)
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://idp.example.test/authorize"))
    expect(api.oauthLink).toHaveBeenCalledWith("oidc", redirect, "secret", undefined)
    expect(sessionStorage.getItem("oauth_binding")).toBe("b1")
    expect(sessionStorage.getItem("oauth_state")).toBe("s1")
  })

  it("asks the second factor of an account that has one", async () => {
    vi.mocked(api.oauthLink).mockResolvedValue({ url: "https://idp.example.test/authorize", state: "s1", binding: "b1" })
    render(<LinkedSignIn totpEnabled />)
    await open()
    fireEvent.change(screen.getByLabelText("linkPassword"), { target: { value: "secret" } })
    fireEvent.change(screen.getByLabelText("linkTotp"), { target: { value: "123456" } })
    fireEvent.click(screen.getByRole("button", { name: /linkContinue/ }))
    await waitFor(() => expect(api.oauthLink).toHaveBeenCalledWith("oidc", redirect, "secret", "123456"))
  })

  it("stays on the page and forgets the password when the link is refused", async () => {
    vi.mocked(api.oauthLink).mockRejectedValue(new Error("invalid credentials"))
    render(<LinkedSignIn totpEnabled={false} />)
    await open()
    fireEvent.change(screen.getByLabelText("linkPassword"), { target: { value: "wrong" } })
    fireEvent.click(screen.getByRole("button", { name: /linkContinue/ }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("invalid credentials"))
    expect((screen.getByLabelText("linkPassword") as HTMLInputElement).value).toBe("")
    expect(assign).not.toHaveBeenCalled()
    expect(sessionStorage.length).toBe(0)
  })

  it("shows nothing without enabled providers", async () => {
    vi.mocked(api.listEnabledOAuthProviders).mockResolvedValue([])
    const { container } = render(<LinkedSignIn totpEnabled={false} />)
    await waitFor(() => expect(api.listEnabledOAuthProviders).toHaveBeenCalled())
    expect(container.textContent).toBe("")
  })
})
