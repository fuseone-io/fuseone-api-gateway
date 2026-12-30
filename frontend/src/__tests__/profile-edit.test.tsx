// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import ProfileContent from "@/app/(dashboard)/settings/profile/page"
import { api, ApiError } from "@/lib/api-client"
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
  vi.resetAllMocks()
})

async function save(email: string) {
  render(<ProfileContent />)
  fireEvent.change(await screen.findByDisplayValue("ana@example.com"), { target: { value: email } })
  fireEvent.click(screen.getByRole("button", { name: "saveChanges" }))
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
