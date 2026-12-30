// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import ProfileContent from "@/app/(dashboard)/settings/profile/page"
import { api, ApiError } from "@/lib/api-client"
import { EnvironmentChangedError } from "@/lib/active-environment"
import type { User } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { me: vi.fn(), updateProfile: vi.fn() } }
})
vi.mock("@/components/linked-sign-in", () => ({ LinkedSignIn: () => null }))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
// The api client wraps toast.error when loaded: watch the function it calls.
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))

const ana: User = {
  id: "u1",
  username: "ana",
  email: "ana@example.com",
  display_name: "Ana",
  role_id: "r1",
  role_name: "developer",
  is_active: true,
  totp_enabled: false,
  created_at: "2026-12-30T10:00:00Z",
  updated_at: "2026-12-30T10:00:00Z",
} as User

beforeEach(() => {
  vi.mocked(api.me).mockResolvedValue(ana)
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

async function save(email: string) {
  render(<ProfileContent />)
  fireEvent.change(await screen.findByDisplayValue("ana@example.com"), { target: { value: email } })
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "saveChanges" })) })
}

describe("console profile edit", () => {
  it("says when the email belongs to another account, keeping the edit", async () => {
    vi.mocked(api.updateProfile).mockRejectedValue(new ApiError("Email already in use", 409, "EMAIL_TAKEN"))
    await save("rui@example.com")
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("emailTaken"))
    expect(toast.success).not.toHaveBeenCalled()
    expect(screen.getByDisplayValue("rui@example.com")).toBeTruthy()
  })

  it("tells an internal failure in the console's words", async () => {
    vi.mocked(api.updateProfile).mockRejectedValue(new ApiError("Failed to update profile", 500, "INTERNAL"))
    await save("ana.lima@example.com")
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("failedUpdateProfile"))
  })

  // Use the real PUT client. An intermediary can return HTML or no
  // body, and a failed fetch has no HTTP response at all.
  it.each([
    ["502 HTML", () => Promise.resolve(new Response("<html>Bad Gateway</html>", { status: 502 }))],
    ["503 empty", () => Promise.resolve(new Response(null, { status: 503 }))],
    ["network error", () => Promise.reject(new TypeError("Failed to fetch"))],
  ] as const)("uses the localized failure for %s and keeps the edit", async (_, answer) => {
    const client = await vi.importActual<typeof import("@/lib/api-client")>("@/lib/api-client")
    vi.mocked(api.updateProfile).mockImplementation(client.api.updateProfile)
    const send = vi.fn(answer)
    vi.stubGlobal("localStorage", { getItem: () => null })
    vi.stubGlobal("fetch", send)

    await save("edited@example.com")

    await waitFor(() => expect(shown.error).toHaveBeenCalledTimes(1))
    expect(send).toHaveBeenCalledTimes(1)
    expect(shown.error).toHaveBeenCalledWith("failedUpdateProfile")
    expect(toast.success).not.toHaveBeenCalled()
    expect(screen.getByDisplayValue("edited@example.com")).toBeTruthy()
  })

  it("stays quiet when the tab changed environment during the save", async () => {
    vi.mocked(api.updateProfile).mockRejectedValue(new EnvironmentChangedError())
    await save("edited@example.com")
    await waitFor(() => expect(screen.getByRole("button", { name: "saveChanges" })).toBeEnabled())
    expect(shown.error).not.toHaveBeenCalled()
    expect(toast.success).not.toHaveBeenCalled()
  })

  it("keeps the reason of a refused request", async () => {
    vi.mocked(api.updateProfile).mockRejectedValue(new ApiError("display_name is required", 400, "BAD_REQUEST"))
    await save("ana.lima@example.com")
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("display_name is required"))
  })

  it("shows the account as the backend answers it", async () => {
    vi.mocked(api.updateProfile).mockResolvedValue({ ...ana, email: "ana.lima@example.com", display_name: "Ana" })
    await save("ana.lima@example.com")
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("profileUpdated"))
    expect(api.updateProfile).toHaveBeenCalledWith({ display_name: "Ana", email: "ana.lima@example.com" })
  })
})
