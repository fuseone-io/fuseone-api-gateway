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
  return {
    ...actual,
    api: { me: vi.fn(), changePassword: vi.fn(), totpSetup: vi.fn(), totpEnable: vi.fn(), totpDisable: vi.fn() },
  }
})
vi.mock("@/components/linked-sign-in", () => ({ LinkedSignIn: () => null }))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
// The api client wraps toast.error when loaded: watch the function it calls.
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))

const ana = {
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

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

const click = async (name: string) => {
  const buttons = await screen.findAllByRole("button", { name })
  await act(async () => { fireEvent.click(buttons[buttons.length - 1]) })
}
const type = async (placeholder: string, value: string) => {
  fireEvent.change(await screen.findByPlaceholderText(placeholder), { target: { value } })
}

type Action = {
  name: string
  call: "changePassword" | "totpSetup" | "totpEnable" | "totpDisable"
  failure: string
  enabled?: boolean
  // path of the real client's request
  path: string
  drive: () => Promise<void>
}

const actions: Action[] = [
  {
    name: "change the password", call: "changePassword", failure: "failedChangePassword", path: "/api/auth/profile/password",
    drive: async () => {
      await type("currentPasswordPlaceholder", "old-secret-1")
      await type("newPasswordPlaceholder", "new-secret-2")
      await type("confirmPasswordPlaceholder", "new-secret-2")
      await click("changePassword")
    },
  },
  {
    name: "set up 2FA", call: "totpSetup", failure: "failedSetup2FA", path: "/api/auth/totp/setup",
    drive: () => click("enable2FA"),
  },
  {
    name: "enable 2FA", call: "totpEnable", failure: "failedEnable2FA", path: "/api/auth/totp/enable",
    drive: async () => {
      vi.mocked(api.totpSetup).mockResolvedValue({ secret: "JBSWY3DPEHPK3PXP", url: "otpauth://totp/x?secret=JBSWY3DPEHPK3PXP" })
      await click("enable2FA")
      await type("000000", "123456")
      await click("verifyAndEnable")
    },
  },
  {
    name: "disable 2FA", call: "totpDisable", failure: "failedDisable2FA", enabled: true, path: "/api/auth/totp/disable",
    drive: async () => {
      await click("disable2FA")
      await type("enterPasswordConfirm", "old-secret-1")
      await click("disable2FA")
    },
  },
]

describe.each(actions)("console: $name", (action) => {
  beforeEach(() => {
    vi.mocked(api.me).mockResolvedValue({ ...ana, totp_enabled: !!action.enabled })
  })

  async function attempt(failure: unknown) {
    vi.mocked(api[action.call]).mockRejectedValue(failure)
    render(<ProfileContent />)
    await action.drive()
  }

  it.each([
    ["a server failure", new ApiError("Failed", 500, "INTERNAL")],
    ["an unavailable gateway", new ApiError("Request failed (503)", 503)],
    ["a network failure", new TypeError("Failed to fetch")],
  ])("tells %s in the console's words", async (_, failure) => {
    await attempt(failure)
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith(action.failure))
    expect(toast.success).not.toHaveBeenCalled()
  })

  it("tells a non-JSON answer in the console's words", async () => {
    const client = await vi.importActual<typeof import("@/lib/api-client")>("@/lib/api-client")
    vi.mocked(api[action.call]).mockImplementation(client.api[action.call] as never)
    const send = vi.fn((url: string) =>
      String(url).endsWith(action.path)
        ? Promise.resolve(new Response("<html>Bad Gateway</html>", { status: 502 }))
        : Promise.reject(new Error(`unexpected ${url}`)),
    )
    vi.stubGlobal("localStorage", { getItem: () => null })
    vi.stubGlobal("fetch", send)
    render(<ProfileContent />)
    await action.drive()
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith(action.failure))
    expect(shown.error).toHaveBeenCalledTimes(1)
  })

  it("keeps the reason of a refused request", async () => {
    await attempt(new ApiError("The password changed meanwhile", 409, "CONFLICT"))
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("The password changed meanwhile"))
  })

  it("stays quiet when the tab changed environment", async () => {
    await attempt(new EnvironmentChangedError())
    await waitFor(() => expect(api[action.call]).toHaveBeenCalled())
    expect(shown.error).not.toHaveBeenCalled()
  })
})
