// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import UsersContent from "@/app/(dashboard)/settings/users/page"
import { api, ApiError } from "@/lib/api-client"
import { EnvironmentChangedError } from "@/lib/active-environment"
import type { Role, User } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: {
      me: vi.fn(),
      listUsers: vi.fn(),
      listRoles: vi.fn(),
      createUser: vi.fn(),
      updateUser: vi.fn(),
      resetPassword: vi.fn(),
      deleteUser: vi.fn(),
    },
  }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
// The api client wraps toast.error when loaded: watch the function it calls.
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))

const roles = [
  { id: "r1", name: "developer" },
  { id: "r2", name: "admin" },
] as Role[]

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

beforeEach(() => {
  vi.mocked(api.me).mockResolvedValue({ ...ana, id: "me" })
  vi.mocked(api.listUsers).mockResolvedValue({ data: [ana], total: 1 })
  vi.mocked(api.listRoles).mockResolvedValue(roles)
})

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
// The actions of ana's row: reset password, edit, delete.
const rowAction = async (index: number) => {
  const cell = await screen.findByText("ana")
  const row = cell.closest("tr") as HTMLElement
  await act(async () => { fireEvent.click(within(row).getAllByRole("button")[index]) })
}
const openEdit = () => rowAction(1)

describe("console: editing a user sends only what changed", () => {
  beforeEach(() => {
    vi.mocked(api.updateUser).mockResolvedValue(ana)
  })

  it("sends the new display name alone", async () => {
    render(<UsersContent />)
    await openEdit()
    await type("John Doe", "Ana Lima")
    await click("saveChanges")
    await waitFor(() => expect(api.updateUser).toHaveBeenCalledTimes(1))
    expect(api.updateUser).toHaveBeenCalledWith("u1", { display_name: "Ana Lima" })
  })

  it("sends a cleared email as empty", async () => {
    render(<UsersContent />)
    await openEdit()
    await type("john@example.com", "  ")
    await click("saveChanges")
    await waitFor(() => expect(api.updateUser).toHaveBeenCalledWith("u1", { email: "" }))
  })

  it("sends a deactivation alone", async () => {
    render(<UsersContent />)
    await openEdit()
    await act(async () => { fireEvent.click(await screen.findByRole("switch")) })
    await click("saveChanges")
    await waitFor(() => expect(api.updateUser).toHaveBeenCalledWith("u1", { is_active: false }))
  })

  it("sends the trimmed username and email it changed", async () => {
    render(<UsersContent />)
    await openEdit()
    await type("john.doe", " ana.lima ")
    await type("john@example.com", " ana.lima@example.com ")
    await click("saveChanges")
    await waitFor(() =>
      expect(api.updateUser).toHaveBeenCalledWith("u1", { username: "ana.lima", email: "ana.lima@example.com" }),
    )
  })

  it("leaves stored spacing alone when only the status changes", async () => {
    const stored = { ...ana, username: " ana ", display_name: " Ana ", email: " ana@example.com " }
    vi.mocked(api.listUsers).mockResolvedValue({ data: [stored], total: 1 })
    render(<UsersContent />)
    await openEdit()
    await act(async () => { fireEvent.click(await screen.findByRole("switch")) })
    await click("saveChanges")
    expect(api.updateUser).toHaveBeenCalledWith("u1", { is_active: false })
  })

  it("can deactivate an account registered without a display name", async () => {
    vi.mocked(api.listUsers).mockResolvedValue({ data: [{ ...ana, display_name: "" }], total: 1 })
    render(<UsersContent />)
    await openEdit()
    await act(async () => { fireEvent.click(await screen.findByRole("switch")) })
    await click("saveChanges")
    expect(api.updateUser).toHaveBeenCalledWith("u1", { is_active: false })
    expect(shown.error).not.toHaveBeenCalled()
  })

  it("still refuses clearing an existing display name", async () => {
    render(<UsersContent />)
    await openEdit()
    await type("John Doe", "  ")
    await click("saveChanges")
    expect(shown.error).toHaveBeenCalledWith("displayNameRequired")
    expect(api.updateUser).not.toHaveBeenCalled()
  })

  it("closes an unchanged account without writing or fetching the lists again", async () => {
    vi.mocked(api.listUsers).mockResolvedValue({ data: [{ ...ana, display_name: " Ana " }], total: 1 })
    render(<UsersContent />)
    await openEdit()
    await click("saveChanges")
    await waitFor(() => expect(screen.queryByPlaceholderText("John Doe")).toBeNull())
    expect(api.updateUser).not.toHaveBeenCalled()
    expect(api.listUsers).toHaveBeenCalledTimes(1)
    expect(api.listRoles).toHaveBeenCalledTimes(1)
  })

  it("does not write an account it did not change", async () => {
    render(<UsersContent />)
    await openEdit()
    await type("John Doe", " Ana ")
    await click("saveChanges")
    await waitFor(() => expect(screen.queryByPlaceholderText("John Doe")).toBeNull())
    expect(api.updateUser).not.toHaveBeenCalled()
    expect(api.listUsers).toHaveBeenCalledTimes(1)
    expect(api.listRoles).toHaveBeenCalledTimes(1)
    expect(shown.error).not.toHaveBeenCalled()
  })
})

type Action = {
  name: string
  call: "createUser" | "updateUser" | "resetPassword" | "deleteUser" | "listUsers"
  failure: string
  drive: () => Promise<void>
}

const actions: Action[] = [
  {
    name: "create a user", call: "createUser", failure: "failedToSave",
    drive: async () => {
      await click("addUser")
      await type("john.doe", "rui")
      await type("John Doe", "Rui")
      await type("minSixChars", "secret-1")
      await click("createUser")
    },
  },
  {
    name: "edit a user", call: "updateUser", failure: "failedToSave",
    drive: async () => {
      await openEdit()
      await type("John Doe", "Ana Lima")
      await click("saveChanges")
    },
  },
  {
    name: "reset a password", call: "resetPassword", failure: "failedToResetPassword",
    drive: async () => {
      await rowAction(0)
      await type("minSixChars", "secret-2")
      await click("resetPassword")
    },
  },
  {
    name: "delete a user", call: "deleteUser", failure: "failedToDelete",
    drive: async () => {
      await rowAction(2)
      await click("delete")
    },
  },
  {
    name: "list the users", call: "listUsers", failure: "failedToLoad",
    drive: async () => {},
  },
]

describe.each(actions)("console: $name", (action) => {
  async function attempt(failure: unknown) {
    if (action.call === "listUsers") {
      vi.mocked(api.listUsers).mockRejectedValue(failure)
    } else {
      vi.mocked(api[action.call]).mockRejectedValue(failure)
    }
    render(<UsersContent />)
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
    vi.stubGlobal("localStorage", { getItem: () => null })
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(new Response("<html>Bad Gateway</html>", { status: 502 }))))
    render(<UsersContent />)
    await action.drive()
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith(action.failure))
    expect(shown.error).toHaveBeenCalledTimes(1)
  })

  it("keeps the reason of a refused request", async () => {
    await attempt(new ApiError("Role not found", 400, "BAD_REQUEST"))
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("Role not found"))
  })

  it("stays quiet when the tab changed environment", async () => {
    await attempt(new EnvironmentChangedError())
    await waitFor(() => expect(api[action.call]).toHaveBeenCalled())
    expect(shown.error).not.toHaveBeenCalled()
  })
})

describe.each(actions.filter((a) => a.call === "createUser" || a.call === "updateUser"))(
  "console: $name with a name already in use",
  (action) => {
    it.each([
      ["USERNAME_TAKEN", "usernameTaken"],
      ["EMAIL_TAKEN", "emailTaken"],
    ])("tells %s in the console's words", async (code, message) => {
      vi.mocked(api[action.call as "createUser"]).mockRejectedValue(new ApiError("Conflict", 409, code))
      render(<UsersContent />)
      await action.drive()
      await waitFor(() => expect(shown.error).toHaveBeenCalledWith(message))
      expect(toast.success).not.toHaveBeenCalled()
    })
  },
)
