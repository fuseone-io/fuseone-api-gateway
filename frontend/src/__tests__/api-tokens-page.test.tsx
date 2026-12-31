// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import ApiTokensContent from "@/app/(dashboard)/settings/api-tokens/page"
import { EnvironmentScope } from "@/components/environment-scope"
import { useEnvironmentStore } from "@/stores/environment-store"
import { api, ApiError } from "@/lib/api-client"
import * as tokenOptions from "@/lib/api-tokens"
import { useApiTokenStore } from "@/stores/api-token-store"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"
import type { Role, User } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: {
      me: vi.fn(),
      getUser: vi.fn(),
      listRoles: vi.fn(),
      listApiTokens: vi.fn(),
      createApiToken: vi.fn(),
      revokeApiToken: vi.fn(),
    },
  }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
// The api client wraps toast.error when loaded: watch the function it calls.
const shown = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: shown.success, error: shown.error } }))
const nav = vi.hoisted(() => ({ params: new URLSearchParams(), replace: vi.fn() }))
vi.mock("next/navigation", () => ({
  useSearchParams: () => nav.params,
  usePathname: () => "/settings",
  useRouter: () => ({ replace: nav.replace, push: vi.fn() }),
}))

const SECRET = "fogw_abcdefg0123456789012345678901234567890123"

const me = (permissions: string[]) =>
  ({ id: "me", username: "ana", display_name: "Ana", role_id: "r1", role_name: "dev", is_active: true,
    totp_enabled: false, created_at: "", updated_at: "", permissions }) as User

const token = (over: Partial<ApiToken> = {}): ApiToken => ({
  id: "t1",
  name: "terraform",
  description: "infra pipeline",
  owner_id: "me",
  owner_username: "ana",
  prefix: "fogw_abcdefg",
  permissions: ["routes:read"],
  expires_at: "2027-03-30T12:00:00Z",
  created_at: "2026-12-30T12:00:00Z",
  status: "active",
  ...over,
})

const bot = { id: "u2", username: "ci-bot", display_name: "CI", role_id: "r9", role_name: "automation",
  is_active: true, totp_enabled: false, created_at: "", updated_at: "" } as User

beforeEach(() => {
  nav.params = new URLSearchParams()
  useApiTokenStore.setState({ ownerId: null, tokens: [], loading: false })
  vi.mocked(api.me).mockResolvedValue(me(["routes:read", "routes:write"]))
  vi.mocked(api.listApiTokens).mockResolvedValue([token(), token({ id: "t2", name: "old", prefix: "fogw_zyxwvut", status: "revoked", revoked_at: "2026-12-30T13:00:00Z" })])
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

const click = async (name: string | RegExp) => {
  const buttons = await screen.findAllByRole("button", { name })
  await act(async () => { fireEvent.click(buttons[buttons.length - 1]) })
}

const open = async () => {
  render(<ApiTokensContent />)
  await screen.findByText("terraform")
}

describe("API tokens page", () => {
  it("lists the caller's tokens by their prefix, with their status explained", async () => {
    await open()
    expect(api.listApiTokens).toHaveBeenCalledWith(undefined)
    expect(screen.getByText("fogw_abcdefg…")).toBeInTheDocument()
    expect(screen.getByText("status.active")).toBeInTheDocument()
    expect(screen.getByText("status.revoked")).toBeInTheDocument()
    for (const note of ["statusNote", "passwordResetNote", "auditNote", "lastUsedNote"]) {
      expect(screen.getByText(note)).toBeInTheDocument()
    }
    // Only a token still in force can be revoked.
    expect(screen.getAllByRole("button", { name: "revoke" })).toHaveLength(1)
  })

  it("offers only what the caller holds and shows the new token once", async () => {
    const setItem = vi.fn()
    vi.stubGlobal("localStorage", { getItem: () => null, setItem, removeItem: vi.fn() })
    vi.stubGlobal("sessionStorage", { getItem: () => null, setItem, removeItem: vi.fn() })
    const answer: CreatedApiToken = { ...token({ id: "t3", name: "ci" }), token: SECRET }
    vi.mocked(api.createApiToken).mockResolvedValue(answer)
    await open()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("checkbox", { name: "routes:read" })).toBeInTheDocument()
    expect(within(dialog).getByRole("checkbox", { name: "routes:write" })).toBeInTheDocument()
    expect(within(dialog).queryByRole("checkbox", { name: /wildcard/ })).toBeNull()
    expect(within(dialog).queryByText("usersWriteNote")).toBeNull()

    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "  ci  " } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    await click("create")

    expect(api.createApiToken).toHaveBeenCalledTimes(1)
    const sent = vi.mocked(api.createApiToken).mock.calls[0][0]
    expect(sent).toMatchObject({ name: "ci", permissions: ["routes:read"] })
    expect(sent.owner_id).toBeUndefined()
    expect(Date.parse(sent.expires_at)).toBeGreaterThan(Date.now())

    expect(await screen.findByDisplayValue(SECRET)).toBeInTheDocument()
    expect(screen.getByText("secretOnce")).toBeInTheDocument()
    // The secret stays in the dialog alone: not in the list, the store or storage.
    expect(JSON.stringify(useApiTokenStore.getState())).not.toContain(SECRET)
    expect(useApiTokenStore.getState().tokens.map((t) => t.id)).toContain("t3")
    expect(setItem.mock.calls.flat().join(" ")).not.toContain(SECRET)

    await click("done")
    await waitFor(() => expect(screen.queryByDisplayValue(SECRET)).toBeNull())
    expect(document.body.innerHTML).not.toContain(SECRET)
  })

  it("copies the new token", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } })
    vi.mocked(api.createApiToken).mockResolvedValue({ ...token({ id: "t3" }), token: SECRET })
    await open()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "ci" } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    await click("create")
    await screen.findByDisplayValue(SECRET)
    await click("copy")
    expect(writeText).toHaveBeenCalledWith(SECRET)
    expect(shown.success).toHaveBeenCalledWith("copied")
  })

  it("sends a creation once and never repeats it", async () => {
    let fail: (e: unknown) => void = () => {}
    vi.mocked(api.createApiToken).mockReturnValue(new Promise((_, reject) => { fail = reject }))
    await open()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "ci" } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    const create = within(dialog).getByRole("button", { name: /create|creating/ })
    await act(async () => {
      fireEvent.click(create)
      fireEvent.click(create)
    })
    await act(async () => { fail(new ApiError("permission not held: routes:read", 403)) })
    expect(api.createApiToken).toHaveBeenCalledTimes(1)
    expect(shown.error).toHaveBeenCalledWith("permission not held: routes:read")
    // The form stays as filled, for the user to decide.
    expect(within(dialog).getByLabelText("name")).toHaveValue("ci")
    expect(within(dialog).getByRole("button", { name: "create" })).toBeEnabled()
  })

  it("asks for a name and a permission before creating", async () => {
    await open()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("button", { name: "create" })).toBeDisabled()
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "   " } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    expect(within(dialog).getByRole("button", { name: "create" })).toBeDisabled()
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "ci" } })
    expect(within(dialog).getByRole("button", { name: "create" })).toBeEnabled()
  })

  it.each([["name", 100], ["description", 500]] as const)("counts %s as the server does", async (field, limit) => {
    await open()
    await click("newToken")
    const form = within(screen.getByRole("dialog"))
    fireEvent.change(form.getByLabelText("name"), { target: { value: "ci" } })
    fireEvent.click(form.getByRole("checkbox", { name: "routes:read" }))
    const input = form.getByLabelText(field)
    const submit = form.getByRole("button", { name: "create" })
    const full = "🍋".repeat(limit)
    fireEvent.change(input, { target: { value: full + "x" } })
    expect(submit).toBeDisabled()
    expect(input).toHaveAttribute("aria-invalid", "true")
    fireEvent.change(input, { target: { value: " " + full + " " } })
    expect(submit).toBeEnabled()
    // Native maxlength would cut the valid value in half in a browser.
    expect(input).not.toHaveAttribute("maxlength")
    vi.mocked(api.createApiToken).mockResolvedValue({ ...token(), token: SECRET })
    await click("create")
    expect(api.createApiToken).toHaveBeenCalledWith(expect.objectContaining({ [field]: full }))
  })

  it("revokes after a confirmation", async () => {
    vi.mocked(api.revokeApiToken).mockResolvedValue(token({ status: "revoked", revoked_at: "2026-12-30T14:00:00Z" }))
    await open()
    await click("revoke")
    expect(api.revokeApiToken).not.toHaveBeenCalled()
    await click("revokeConfirm")
    expect(api.revokeApiToken).toHaveBeenCalledWith("t1")
    await waitFor(() => expect(screen.getAllByText("status.revoked")).toHaveLength(2))
    expect(screen.queryByRole("button", { name: "revoke" })).toBeNull()
  })

  it("offers the wildcard only when the session and the owner hold it, and flags users:write", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["*"]))
    await open()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("checkbox", { name: /wildcard/ })).toBeInTheDocument()
    expect(within(dialog).getByText("wildcardNote")).toBeInTheDocument()
    expect(within(dialog).getByRole("checkbox", { name: "users:write" })).toBeInTheDocument()
    expect(within(dialog).getByText("usersWriteNote")).toBeInTheDocument()
  })
})

describe("another user's API tokens", () => {
  beforeEach(() => {
    nav.params = new URLSearchParams("tab=api-tokens&owner=u2")
    vi.mocked(api.getUser).mockResolvedValue(bot)
    vi.mocked(api.listRoles).mockResolvedValue([
      { id: "r9", name: "automation", permissions: ["routes:read", "users:write"] } as Role,
    ])
    vi.mocked(api.listApiTokens).mockResolvedValue([token({ owner_id: "u2", owner_username: "ci-bot" })])
  })

  it("can be read with users:read, but not changed", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["users:read", "routes:read"]))
    await open()
    expect(api.listApiTokens).toHaveBeenCalledWith("u2")
    expect(screen.getByText(/ownerTitle/)).toHaveTextContent("ci-bot")
    expect(screen.getByText("dedicatedUserNote")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()
    expect(screen.queryByRole("button", { name: "revoke" })).toBeNull()
  })

  it("are issued with users:write, within the owner's role", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["*"]))
    vi.mocked(api.createApiToken).mockResolvedValue({ ...token({ id: "t9", owner_id: "u2" }), token: SECRET })
    await open()
    expect(screen.getAllByRole("button", { name: "revoke" })).toHaveLength(1)
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("checkbox", { name: "routes:read" })).toBeInTheDocument()
    expect(within(dialog).queryByRole("checkbox", { name: "routes:write" })).toBeNull()
    // The owner's role lists permissions: no wildcard.
    expect(within(dialog).queryByRole("checkbox", { name: /wildcard/ })).toBeNull()
    expect(within(dialog).getByText("usersWriteNote")).toBeInTheDocument()
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "deploy" } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    await click("create")
    expect(vi.mocked(api.createApiToken).mock.calls[0][0]).toMatchObject({ owner_id: "u2", permissions: ["routes:read"] })
  })

  it("of an inactive owner cannot be issued", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["*"]))
    vi.mocked(api.getUser).mockResolvedValue({ ...bot, is_active: false })
    await open()
    expect(screen.getByText("ownerInactive")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()
  })

  it("need users:read", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["routes:read"]))
    render(<ApiTokensContent />)
    expect(await screen.findByText("ownerNotAllowed")).toBeInTheDocument()
    expect(api.getUser).not.toHaveBeenCalled()
    expect(api.listApiTokens).not.toHaveBeenCalled()
  })

  it("are the caller's own when the owner is the caller", async () => {
    nav.params = new URLSearchParams("tab=api-tokens&owner=me")
    vi.mocked(api.me).mockResolvedValue(me(["routes:read"]))
    vi.mocked(api.listApiTokens).mockResolvedValue([token()])
    await open()
    expect(api.listApiTokens).toHaveBeenCalledWith(undefined)
    expect(api.getUser).not.toHaveBeenCalled()
    expect(screen.queryByText(/ownerTitle/)).toBeNull()
  })

  it("of a missing owner are not listed", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["users:read"]))
    vi.mocked(api.getUser).mockRejectedValue(new ApiError("User not found", 404))
    render(<ApiTokensContent />)
    expect(await screen.findByText("ownerNotFound")).toBeInTheDocument()
    expect(api.listApiTokens).not.toHaveBeenCalled()
  })
})

describe("API token texts", () => {
  const section = (m: unknown) => (m as { settings: { apiTokens: Record<string, unknown> } }).settings.apiTokens
  const flat = (o: Record<string, unknown>, p = ""): Record<string, string> =>
    Object.fromEntries(
      Object.entries(o).flatMap(([k, v]) =>
        typeof v === "string" ? [[p + k, v]] : Object.entries(flat(v as Record<string, unknown>, p + k + ".")),
      ),
    )

  it("exist in English and Brazilian Portuguese alike", () => {
    expect(Object.keys(flat(section(ptBR))).sort()).toEqual(Object.keys(flat(section(en))).sort())
    expect((en as { settings: { tabs: Record<string, string> } }).settings.tabs.apiTokens).toBeTruthy()
    expect((ptBR as { settings: { tabs: Record<string, string> } }).settings.tabs.apiTokens).toBeTruthy()
  })

  it("say what active means, who owns a token and what a password reset leaves", () => {
    const pt = flat(section(ptBR))
    const enT = flat(section(en))
    expect(pt.statusNote).toMatch(/conta/)
    expect(pt.statusNote).toMatch(/papel/)
    expect(enT.statusNote).toMatch(/role/)
    expect(pt.dedicatedUserNote).toMatch(/conta de serviço/)
    expect(enT.dedicatedUserNote).toMatch(/service account/)
    expect(pt.usersWriteNote).toMatch(/users:write/)
    expect(enT.usersWriteNote).toMatch(/users:write/)
    expect(pt.passwordResetNote).toMatch(/não revoga/)
    expect(enT.passwordResetNote).toMatch(/does not revoke/)
    expect(pt.auditNote).toMatch(/assíncron/)
    expect(enT.auditNote).toMatch(/asynchronous/)
    for (const text of [...Object.values(pt), ...Object.values(enT)]) expect(text).not.toMatch(/APISIX/i)
  })
})

describe("token dialogs and account context", () => {
  async function fill() {
    await click("newToken")
    const form = within(screen.getByRole("dialog"))
    fireEvent.change(form.getByLabelText("name"), { target: { value: "deploy" } })
    fireEvent.click(form.getByRole("checkbox", { name: "routes:read" }))
  }

  it("keeps a pending creation and the one-time answer through environment selection", async () => {
    nav.params = new URLSearchParams("tab=api-tokens")
    let answer!: (created: CreatedApiToken) => void
    vi.mocked(api.createApiToken).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    render(<EnvironmentScope><ApiTokensContent /></EnvironmentScope>)
    await screen.findByText("terraform")
    await fill()
    await click("create")
    await act(async () => useEnvironmentStore.getState().setActiveEnvironment("first-default"))
    expect(screen.getByRole("dialog")).toBeInTheDocument()
    await act(async () => answer({ ...token({ id: "new" }), token: SECRET }))
    expect(screen.getByDisplayValue(SECRET)).toBeInTheDocument()
    await act(async () => useEnvironmentStore.getState().setActiveEnvironment("second-default"))
    expect(screen.getByDisplayValue(SECRET)).toBeInTheDocument()
    expect(api.createApiToken).toHaveBeenCalledTimes(1)
    expect(JSON.stringify(useApiTokenStore.getState())).not.toContain(SECRET)
    await click("done")
    expect(screen.queryByDisplayValue(SECRET)).toBeNull()
  })

  it("still remounts another settings tab on environment change", async () => {
    nav.params = new URLSearchParams("tab=general")
    render(<EnvironmentScope><input aria-label="draft" /></EnvironmentScope>)
    fireEvent.change(screen.getByLabelText("draft"), { target: { value: "old" } })
    await act(async () => useEnvironmentStore.getState().setActiveEnvironment("other-settings"))
    expect(screen.getByLabelText("draft")).toHaveValue("")
  })

  it("does not carry a grant across owners when the URL changes", async ({ onTestFinished }) => {
    // Exercise the real wildcard and owner transition with one visible permission row.
    const group = tokenOptions.permissionsByResource
    const rows = vi.spyOn(tokenOptions, "permissionsByResource").mockImplementation((permissions) =>
      group(permissions.filter((p) => p === "routes:read")),
    )
    onTestFinished(() => rows.mockRestore())
    vi.mocked(api.me).mockResolvedValue(me(["*"]))
    vi.mocked(api.getUser).mockResolvedValue(bot)
    vi.mocked(api.listRoles).mockResolvedValue([{ id: "r9", permissions: ["routes:read"] } as Role])
    const { rerender } = render(<ApiTokensContent />)
    await screen.findByText("terraform")
    await fill()
    const wildcard = screen.getByRole("checkbox", { name: /wildcard/ })
    fireEvent.click(wildcard)
    expect(wildcard).toBeChecked()
    nav.params = new URLSearchParams("tab=api-tokens&owner=u2")
    await act(async () => rerender(<ApiTokensContent />))
    expect(screen.queryByRole("dialog")).toBeNull()
    expect(api.createApiToken).not.toHaveBeenCalled()
  })

  it("also disables creation for the inactive session owner", async () => {
    vi.mocked(api.me).mockResolvedValue({ ...me(["*"]), is_active: false })
    await open()
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()
    expect(screen.getByText("ownerInactive")).toBeInTheDocument()
  })

  it("shows a list failure instead of claiming the list is empty and allows retry", async () => {
    vi.mocked(api.listApiTokens).mockRejectedValueOnce(new SyntaxError("proxy diagnostic"))
    render(<ApiTokensContent />)
    await waitFor(() => expect(api.listApiTokens).toHaveBeenCalled())
    expect(screen.queryByText("empty")).toBeNull()
    expect(screen.getByText("loadFailed")).toBeInTheDocument()
    expect(shown.error).not.toHaveBeenCalledWith("proxy diagnostic")
    await click("retry")
    expect(await screen.findByText("terraform")).toBeInTheDocument()
  })

  it("offers a retry when owner lookup fails", async () => {
    vi.mocked(api.me).mockRejectedValueOnce(new ApiError("upstream diagnostic", 502))
    render(<ApiTokensContent />)
    await waitFor(() => expect(api.me).toHaveBeenCalled())
    expect(shown.error).not.toHaveBeenCalledWith("upstream diagnostic")
    expect(screen.getByText("loadFailed")).toBeInTheDocument()
    await click("retry")
    expect(await screen.findByText("terraform")).toBeInTheDocument()
  })

  it("warns of an uncertain outcome without retrying a failed creation", async () => {
    vi.mocked(api.createApiToken).mockRejectedValue(new TypeError("network diagnostic"))
    await open()
    await fill()
    await click("create")
    expect(shown.error).toHaveBeenCalledWith("createFailed")
    expect(api.createApiToken).toHaveBeenCalledTimes(1)
    expect(screen.getByDisplayValue("deploy")).toBeInTheDocument()
  })

  it("reports a non-JSON revocation failure and keeps the row", async () => {
    vi.mocked(api.revokeApiToken).mockRejectedValue(new SyntaxError("HTML response"))
    await open()
    await click("revoke")
    await click("revokeConfirm")
    expect(shown.error).toHaveBeenCalledWith("revokeFailed")
    expect(screen.getByText("status.active")).toBeInTheDocument()
  })

  it("keeps manual copy available when clipboard access throws synchronously", async () => {
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText: () => { throw new Error("unavailable") } } })
    vi.mocked(api.createApiToken).mockResolvedValue({ ...token(), token: SECRET })
    await open()
    await fill()
    await click("create")
    await click("copy")
    expect(shown.error).toHaveBeenCalledWith("copyFailed")
    expect(screen.getByDisplayValue(SECRET)).toBeInTheDocument()
  })
})

describe("current issuer role", () => {
  it.each([{ grants: ["routes:read"] }, { grants: [] }])("limits own tokens to $grants", async ({ grants }) => {
    const who = { ...me(["*"]), api_token_grants: grants }
    vi.mocked(api.me).mockResolvedValue(who)
    await open()
    await click("newToken")
    expect(screen.queryByRole("checkbox", { name: /wildcard/ })).toBeNull()
    expect(screen.queryByRole("checkbox", { name: "users:write" })).toBeNull()
    if (grants.length) expect(screen.getByRole("checkbox", { name: grants[0] })).toBeInTheDocument()
    else expect(screen.getByText("nothingToGrant")).toBeInTheDocument()
  })

  it("also limits a grant to another owner by the issuer's current role", async () => {
    nav.params = new URLSearchParams("tab=api-tokens&owner=u2")
    const who = { ...me(["*"]), api_token_grants: ["users:write", "routes:read"] }
    vi.mocked(api.me).mockResolvedValue(who)
    vi.mocked(api.getUser).mockResolvedValue(bot)
    vi.mocked(api.listRoles).mockResolvedValue([{ id: "r9", permissions: ["*"] } as Role])
    await open()
    await click("newToken")
    expect(screen.getByRole("checkbox", { name: "routes:read" })).toBeInTheDocument()
    expect(screen.queryByRole("checkbox", { name: "routes:write" })).toBeNull()
    expect(screen.queryByRole("checkbox", { name: /wildcard/ })).toBeNull()
  })

  it("keeps listing but cannot issue for others after losing users:write", async () => {
    nav.params = new URLSearchParams("tab=api-tokens&owner=u2")
    const who = { ...me(["*"]), api_token_grants: ["routes:read"] }
    vi.mocked(api.me).mockResolvedValue(who)
    vi.mocked(api.getUser).mockResolvedValue(bot)
    vi.mocked(api.listRoles).mockResolvedValue([{ id: "r9", permissions: ["*"] } as Role])
    await open()
    expect(api.listApiTokens).toHaveBeenCalledWith("u2")
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()
  })
})
