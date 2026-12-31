// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest"
import ServiceAccountsContent from "@/app/(dashboard)/settings/service-accounts/page"
import { api, ApiError } from "@/lib/api-client"
import { useServiceAccountStore } from "@/stores/service-account-store"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"
import type { User } from "@/types/auth"
import type { AssignableRole, ServiceAccount } from "@/types/service-account"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: {
      me: vi.fn(),
      listServiceAccounts: vi.fn(),
      getServiceAccount: vi.fn(),
      createServiceAccount: vi.fn(),
      updateServiceAccount: vi.fn(),
      retireServiceAccount: vi.fn(),
      listServiceAccountTokens: vi.fn(),
      createServiceAccountToken: vi.fn(),
      revokeServiceAccountToken: vi.fn(),
      listAssignableRoles: vi.fn(),
      // What a manager without users:read must not need.
      listRoles: vi.fn(),
      listUsers: vi.fn(),
      getUser: vi.fn(),
    },
  }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
const shown = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: shown.success, error: shown.error } }))
const nav = vi.hoisted(() => ({ params: new URLSearchParams(), replace: vi.fn() }))
vi.mock("next/navigation", () => ({
  useSearchParams: () => nav.params,
  usePathname: () => "/settings",
  useRouter: () => ({ replace: nav.replace, push: vi.fn() }),
}))

const SECRET = "fogw_abcdefg0123456789012345678901234567890123"
const READ = "service_accounts:read"
const WRITE = "service_accounts:write"

const me = (permissions: string[], grants = permissions) =>
  ({ id: "me", username: "ana", display_name: "Ana", role_id: "r0", role_name: "ops", is_active: true,
    totp_enabled: false, created_at: "", updated_at: "", permissions, api_token_grants: grants }) as User

const account = (over: Partial<ServiceAccount> = {}): ServiceAccount => ({
  id: "sa1",
  username: "terrakube",
  display_name: "Terrakube",
  description: "pipelines",
  role_id: "r1",
  role_name: "automation",
  role_permissions: ["routes:read", "routes:write"],
  status: "active",
  created_by: "me",
  created_by_username: "ana",
  created_at: "2026-12-31T12:00:00Z",
  updated_at: "2026-12-31T12:00:00Z",
  ...over,
})

const token = (over: Partial<ApiToken> = {}): ApiToken => ({
  id: "t1",
  name: "ci",
  description: "",
  owner_id: "sa1",
  owner_username: "terrakube",
  prefix: "fogw_abcdefg",
  permissions: ["routes:read"],
  expires_at: "2027-03-30T12:00:00Z",
  created_at: "2026-12-31T12:00:00Z",
  status: "active",
  ...over,
})

const roles: AssignableRole[] = [
  { id: "r1", name: "automation", description: "", permissions: ["routes:read", "routes:write"] },
  { id: "r2", name: "readers", description: "read only", permissions: ["routes:read"] },
]

const manager = [READ, WRITE, "routes:read", "routes:write"]

// jsdom has no layout: the select's list scrolls and captures the pointer.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn()
  Element.prototype.hasPointerCapture = vi.fn(() => false)
  Element.prototype.releasePointerCapture = vi.fn()
})

beforeEach(() => {
  nav.params = new URLSearchParams("tab=service-accounts")
  useServiceAccountStore.getState().reset()
  vi.mocked(api.me).mockResolvedValue(me(manager))
  vi.mocked(api.listServiceAccounts).mockResolvedValue([account(), account({ id: "sa2", username: "old-ci",
    display_name: "Old CI", status: "retired", retired_at: "2026-12-31T13:00:00Z" })])
  vi.mocked(api.getServiceAccount).mockImplementation(async (id) => {
    if (id === "sa2") return account({ id: "sa2", username: "jenkins", display_name: "Jenkins", description: "builds" })
    if (id === "gone") throw new ApiError("service account not found", 404, "NOT_FOUND")
    return account()
  })
  vi.mocked(api.listServiceAccountTokens).mockResolvedValue([])
  vi.mocked(api.listAssignableRoles).mockResolvedValue(roles)
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

const click = async (name: string | RegExp, scope: HTMLElement = document.body) => {
  const buttons = await within(scope).findAllByRole("button", { name })
  await act(async () => { fireEvent.click(buttons[buttons.length - 1]) })
}

const openAccount = async (id = "sa1") => {
  nav.params = new URLSearchParams(`tab=service-accounts&account=${id}`)
  const view = render(<ServiceAccountsContent />)
  await screen.findByRole("heading", { name: /Terrakube|Jenkins/ })
  return view
}

const noPeopleOrRoles = () => {
  expect(api.listRoles).not.toHaveBeenCalled()
  expect(api.listUsers).not.toHaveBeenCalled()
  expect(api.getUser).not.toHaveBeenCalled()
}

describe("service accounts list", () => {
  it("needs service_accounts:read", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["routes:read", "users:read", "users:write"]))
    render(<ServiceAccountsContent />)
    expect(await screen.findByText("notAllowed")).toBeInTheDocument()
    expect(api.listServiceAccounts).not.toHaveBeenCalled()
  })

  it("shows a reader every account, its role, state and creator, and offers no change", async () => {
    vi.mocked(api.me).mockResolvedValue(me([READ]))
    render(<ServiceAccountsContent />)
    expect(await screen.findByText("terrakube")).toBeInTheDocument()
    expect(screen.getByText("old-ci")).toBeInTheDocument()
    expect(screen.getAllByText("automation").length).toBeGreaterThan(0)
    expect(screen.getByText("status.active")).toBeInTheDocument()
    expect(screen.getByText("status.retired")).toBeInTheDocument()
    expect(screen.getAllByText("ana").length).toBeGreaterThan(0)
    expect(screen.queryByRole("button", { name: "newAccount" })).toBeNull()
    expect(api.listAssignableRoles).not.toHaveBeenCalled()
    noPeopleOrRoles()
  })

  it("asks to try again when the list fails", async () => {
    vi.mocked(api.listServiceAccounts).mockRejectedValueOnce(new Error("down"))
    render(<ServiceAccountsContent />)
    expect(await screen.findByText("loadFailed")).toBeInTheDocument()
    await click("retry")
    expect(await screen.findByText("terrakube")).toBeInTheDocument()
  })
})

describe("creating a service account", () => {
  it("offers only the roles the manager may give, without users:read", async () => {
    vi.mocked(api.createServiceAccount).mockResolvedValue(account({ id: "sa9", username: "ci", display_name: "CI", role_id: "r2", role_name: "readers" }))
    render(<ServiceAccountsContent />)
    await screen.findByText("terrakube")
    await click("newAccount")
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("combobox", { name: "role" }))
    const options = (await screen.findAllByRole("option")).map((o) => o.textContent)
    expect(options).toEqual(["automation", "readers"])
    await act(async () => { fireEvent.click(screen.getByRole("option", { name: "readers" })) })
    fireEvent.change(within(dialog).getByLabelText("username"), { target: { value: " ci " } })
    fireEvent.change(within(dialog).getByLabelText("displayName"), { target: { value: " CI " } })
    fireEvent.change(within(dialog).getByLabelText("description"), { target: { value: " runs pipelines " } })
    await click("create", dialog)
    expect(api.createServiceAccount).toHaveBeenCalledTimes(1)
    expect(api.createServiceAccount).toHaveBeenCalledWith({ username: "ci", display_name: "CI", description: "runs pipelines", role_id: "r2" })
    expect(nav.replace).toHaveBeenCalledWith("/settings?tab=service-accounts&account=sa9", { scroll: false })
    expect(useServiceAccountStore.getState().accounts.map((a) => a.id)).toContain("sa9")
    noPeopleOrRoles()
  })

  it("says when there is no role to give", async () => {
    vi.mocked(api.listAssignableRoles).mockResolvedValue([])
    render(<ServiceAccountsContent />)
    await screen.findByText("terrakube")
    await click("newAccount")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText("noAssignableRoles")).toBeInTheDocument()
    expect(within(dialog).getByRole("button", { name: "create" })).toBeDisabled()
  })

  it("names a taken username in the user's language", async () => {
    vi.mocked(api.createServiceAccount).mockRejectedValue(new ApiError("Username already in use", 409, "USERNAME_TAKEN"))
    render(<ServiceAccountsContent />)
    await screen.findByText("terrakube")
    await click("newAccount")
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("combobox", { name: "role" }))
    const readers = await screen.findByRole("option", { name: "readers" })
    await act(async () => { fireEvent.click(readers) })
    fireEvent.change(within(dialog).getByLabelText("username"), { target: { value: "terrakube" } })
    fireEvent.change(within(dialog).getByLabelText("displayName"), { target: { value: "T" } })
    await click("create", dialog)
    expect(shown.error).toHaveBeenCalledWith("errors.usernameTaken")
    expect(within(dialog).getByLabelText("username")).toHaveValue("terrakube")
  })

  it("counts names as the server does", async () => {
    render(<ServiceAccountsContent />)
    await screen.findByText("terrakube")
    await click("newAccount")
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("combobox", { name: "role" }))
    const readers = await screen.findByRole("option", { name: "readers" })
    await act(async () => { fireEvent.click(readers) })
    fireEvent.change(within(dialog).getByLabelText("displayName"), { target: { value: "CI" } })
    const create = within(dialog).getByRole("button", { name: "create" })
    fireEvent.change(within(dialog).getByLabelText("username"), { target: { value: "🍋".repeat(101) } })
    expect(create).toBeDisabled()
    fireEvent.change(within(dialog).getByLabelText("username"), { target: { value: "🍋".repeat(100) } })
    expect(create).toBeEnabled()
  })
})

describe("a service account", () => {
  it("is shown to a reader without a way to change it", async () => {
    vi.mocked(api.me).mockResolvedValue(me([READ]))
    vi.mocked(api.listServiceAccountTokens).mockResolvedValue([token()])
    await openAccount()
    expect(await screen.findByText("fogw_abcdefg…")).toBeInTheDocument()
    for (const name of ["save", "suspend", "retire", "newToken", "revoke"]) {
      expect(screen.queryByRole("button", { name })).toBeNull()
    }
    expect(api.listAssignableRoles).not.toHaveBeenCalled()
    noPeopleOrRoles()
  })

  it("is not found when gone", async () => {
    nav.params = new URLSearchParams("tab=service-accounts&account=gone")
    render(<ServiceAccountsContent />)
    expect(await screen.findByText("notFound")).toBeInTheDocument()
  })

  it("sends only what changed, and nothing when nothing did", async () => {
    vi.mocked(api.updateServiceAccount).mockResolvedValue(account({ description: "prod" }))
    await openAccount()
    const save = screen.getByRole("button", { name: "save" })
    expect(save).toBeDisabled()
    fireEvent.change(screen.getByLabelText("displayName"), { target: { value: " Terrakube " } })
    expect(save).toBeDisabled()
    fireEvent.change(screen.getByLabelText("description"), { target: { value: "prod" } })
    await click("save")
    expect(api.updateServiceAccount).toHaveBeenCalledTimes(1)
    expect(api.updateServiceAccount).toHaveBeenCalledWith("sa1", { description: "prod" })
    expect(shown.success).toHaveBeenCalledWith("saved")
    await waitFor(() => expect(screen.getByRole("button", { name: "save" })).toBeDisabled())
  })

  it("keeps a current role the manager cannot give, and offers the ones they can", async () => {
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ role_id: "r7", role_name: "deployers" }))
    vi.mocked(api.updateServiceAccount).mockResolvedValue(account({ role_id: "r2", role_name: "readers" }))
    await openAccount()
    expect(screen.getByText("roleOutsideReach")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("combobox", { name: "role" }))
    const options = (await screen.findAllByRole("option")).map((o) => o.textContent)
    expect(options).toEqual(["deployers", "automation", "readers"])
    await act(async () => { fireEvent.click(screen.getByRole("option", { name: "readers" })) })
    await click("save")
    expect(api.updateServiceAccount).toHaveBeenCalledWith("sa1", { role_id: "r2" })
    noPeopleOrRoles()
  })

  it("keeps its role, and claims nothing of it, when the roles to give cannot be read", async () => {
    vi.mocked(api.listAssignableRoles).mockRejectedValue(new Error("down"))
    await openAccount()
    expect(screen.queryByText("roleOutsideReach")).toBeNull()
    expect(screen.getByText("loadFailed")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("combobox", { name: "role" }))
    expect((await screen.findAllByRole("option")).map((o) => o.textContent)).toEqual(["automation"])
  })

  it("is suspended and reactivated, each explained before it is confirmed", async () => {
    vi.mocked(api.updateServiceAccount)
      .mockResolvedValueOnce(account({ status: "suspended" }))
      .mockResolvedValueOnce(account({ status: "active" }))
    await openAccount()
    await click("suspend")
    let confirm = await screen.findByRole("alertdialog")
    expect(within(confirm).getByText("suspendNote")).toBeInTheDocument()
    await click("suspendConfirm", confirm)
    expect(api.updateServiceAccount).toHaveBeenLastCalledWith("sa1", { status: "suspended" })
    expect(shown.success).toHaveBeenCalledWith("suspendedToast")
    expect(await screen.findByText("suspendedNote")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()

    await click("reactivate")
    confirm = await screen.findByRole("alertdialog")
    expect(within(confirm).getByText("reactivateNote")).toBeInTheDocument()
    await click("reactivateConfirm", confirm)
    expect(api.updateServiceAccount).toHaveBeenLastCalledWith("sa1", { status: "active" })
    expect(shown.success).toHaveBeenCalledWith("reactivatedToast")
    await waitFor(() => expect(screen.queryByText("suspendedNote")).toBeNull())
  })

  it("says why a reactivation beyond the manager was refused", async () => {
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ status: "suspended" }))
    vi.mocked(api.updateServiceAccount).mockRejectedValue(new ApiError("role grants a permission not held: routes:write", 403, "FORBIDDEN"))
    await openAccount()
    await click("reactivate")
    await click("reactivateConfirm", await screen.findByRole("alertdialog"))
    expect(shown.error).toHaveBeenCalledWith("errors.forbidden")
    expect(screen.getByText("suspendedNote")).toBeInTheDocument()
  })

  it("is retired only once its tokens are revoked, and then for good", async () => {
    vi.mocked(api.listServiceAccountTokens).mockResolvedValue([token(), token({ id: "t2", name: "old", status: "revoked" })])
    vi.mocked(api.revokeServiceAccountToken).mockResolvedValue(token({ status: "revoked" }))
    vi.mocked(api.retireServiceAccount).mockResolvedValue(account({ status: "retired", retired_at: "2026-12-31T14:00:00Z" }))
    await openAccount()
    expect(await screen.findAllByText("fogw_abcdefg…")).toHaveLength(2)
    expect(await screen.findByText(/revokeTokensFirst/)).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "retire" })).toBeDisabled()

    await click("revoke")
    await click("revokeConfirm", await screen.findByRole("alertdialog"))
    expect(api.revokeServiceAccountToken).toHaveBeenCalledWith("sa1", "t1")
    await waitFor(() => expect(screen.getByRole("button", { name: "retire" })).toBeEnabled())

    await click("retire")
    const confirm = await screen.findByRole("alertdialog")
    expect(within(confirm).getByText("retireNote")).toBeInTheDocument()
    await click("retireConfirm", confirm)
    expect(api.retireServiceAccount).toHaveBeenCalledWith("sa1")
    expect(shown.success).toHaveBeenCalledWith("retiredToast")
    expect(await screen.findByText("retiredNote")).toBeInTheDocument()
    for (const name of ["save", "suspend", "reactivate", "retire", "newToken"]) {
      expect(screen.queryByRole("button", { name })).toBeNull()
    }
  })

  it("names a retirement refused for live tokens", async () => {
    vi.mocked(api.retireServiceAccount).mockRejectedValue(new ApiError("revoke the service account's tokens first", 409, "TOKENS_ACTIVE"))
    await openAccount()
    await click("retire")
    await click("retireConfirm", await screen.findByRole("alertdialog"))
    expect(shown.error).toHaveBeenCalledWith("errors.tokensActive")
  })

  it("shows when it was retired", async () => {
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ status: "retired", retired_at: "2026-12-31T14:00:00Z" }))
    await openAccount()
    expect(screen.getByText("retiredNote")).toBeInTheDocument()
    expect(screen.getByText(/retiredOn/)).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "save" })).toBeNull()
  })
})

describe("a service account's tokens", () => {
  it("are offered only what the issuer and the account's role share, never what manages accounts", async () => {
    vi.mocked(api.me).mockResolvedValue(me(["*"], ["*"]))
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ role_permissions: ["*"] }))
    await openAccount()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("checkbox", { name: "routes:write" })).toBeInTheDocument()
    for (const refused of ["users:write", "service_accounts:write"]) {
      expect(within(dialog).queryByRole("checkbox", { name: refused })).toBeNull()
    }
    expect(within(dialog).queryByRole("checkbox", { name: /wildcard/ })).toBeNull()
    expect(within(dialog).getByText("serviceTokenNote")).toBeInTheDocument()
  })

  it("show the new token once, and keep it nowhere", async () => {
    const setItem = vi.fn()
    vi.stubGlobal("localStorage", { getItem: () => null, setItem, removeItem: vi.fn() })
    vi.stubGlobal("sessionStorage", { getItem: () => null, setItem, removeItem: vi.fn() })
    vi.mocked(api.me).mockResolvedValue(me(manager, ["routes:read", "users:read"]))
    const created: CreatedApiToken = { ...token({ id: "t3" }), token: SECRET }
    vi.mocked(api.createServiceAccountToken).mockResolvedValue(created)
    await openAccount()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    // The issuer's grants and the account's role share routes:read alone.
    expect(within(dialog).getAllByRole("checkbox").map((c) => c.getAttribute("id"))).toEqual(["api-token-perm-routes:read"])
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: " ci " } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    await click("create", dialog)
    expect(api.createServiceAccountToken).toHaveBeenCalledTimes(1)
    const [id, sent] = vi.mocked(api.createServiceAccountToken).mock.calls[0]
    expect(id).toBe("sa1")
    expect(sent).toMatchObject({ name: "ci", permissions: ["routes:read"] })
    expect("owner_id" in sent).toBe(false)
    expect(await screen.findByDisplayValue(SECRET)).toBeInTheDocument()
    expect(JSON.stringify(useServiceAccountStore.getState())).not.toContain(SECRET)
    expect(useServiceAccountStore.getState().tokens.map((t) => t.id)).toContain("t3")
    expect(setItem.mock.calls.flat().join(" ")).not.toContain(SECRET)
    await click("done")
    await waitFor(() => expect(screen.queryByDisplayValue(SECRET)).toBeNull())
    expect(document.body.innerHTML).not.toContain(SECRET)
  })

  it("name an issuance refused for a suspended account", async () => {
    vi.mocked(api.createServiceAccountToken).mockRejectedValue(new ApiError("service account is suspended", 409, "SERVICE_ACCOUNT_SUSPENDED"))
    await openAccount()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "ci" } })
    await act(async () => { fireEvent.click(within(dialog).getByRole("checkbox", { name: "routes:read" })) })
    await click("create", dialog)
    expect(shown.error).toHaveBeenCalledWith("errors.suspended")
  })
})

describe("another service account", () => {
  it("starts afresh: no draft, token or secret of the one before", async () => {
    vi.mocked(api.listServiceAccountTokens).mockImplementation(async (id) => (id === "sa1" ? [token()] : []))
    const view = await openAccount("sa1")
    expect(await screen.findByText("fogw_abcdefg…")).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText("description"), { target: { value: "half typed" } })
    nav.params = new URLSearchParams("tab=service-accounts&account=sa2")
    view.rerender(<ServiceAccountsContent />)
    expect(await screen.findByRole("heading", { name: /Jenkins/ })).toBeInTheDocument()
    await waitFor(() => expect(screen.getByLabelText("description")).toHaveValue("builds"))
    expect(screen.queryByText("fogw_abcdefg…")).toBeNull()
    expect(screen.queryByDisplayValue("half typed")).toBeNull()
  })

  it("ignores the answers of the one before", async () => {
    let late: (t: ApiToken[]) => void = () => {}
    vi.mocked(api.listServiceAccountTokens).mockImplementation((id) =>
      id === "sa1" ? new Promise((resolve) => { late = resolve }) : Promise.resolve([]))
    const view = await openAccount("sa1")
    nav.params = new URLSearchParams("tab=service-accounts&account=sa2")
    view.rerender(<ServiceAccountsContent />)
    await screen.findByRole("heading", { name: /Jenkins/ })
    await act(async () => { late([token()]) })
    expect(screen.queryByText("fogw_abcdefg…")).toBeNull()
    expect(useServiceAccountStore.getState().tokens).toEqual([])
  })
})

describe("service account messages", () => {
  const keys = [
    "heading", "subtitle", "notAllowed", "newAccount", "loadFailed", "retry", "empty", "username", "displayName",
    "description", "role", "statusLabel", "createdBy", "createdAt", "manage", "create", "creating", "cancel",
    "created", "createTitle", "createDescription", "noAssignableRoles", "back", "notFound", "save", "saving",
    "saved", "roleOutsideReach", "suspend", "suspendTitle", "suspendNote", "suspendConfirm", "suspendedToast",
    "suspendedNote", "reactivate", "reactivateTitle", "reactivateNote", "reactivateConfirm", "reactivatedToast",
    "retire", "retireTitle", "retireNote", "retireConfirm", "retiredToast", "revokeTokensFirst", "retiredOn",
    "retiredNote", "tokens", "tokensNote", "newToken", "serviceTokenNote", "tooLong", "actionFailed",
    "status.active", "status.suspended", "status.retired", "errors.suspended", "errors.retired",
    "errors.tokensActive", "errors.usernameTaken", "errors.forbidden", "errors.notFound",
  ]
  it.each([["en", en], ["pt-BR", ptBR]])("exist in %s", (_, messages) => {
    const section = (messages as unknown as { settings: { serviceAccounts: Record<string, unknown> } }).settings.serviceAccounts
    const get = (k: string) => k.split(".").reduce<unknown>((v, p) => (v as Record<string, unknown>)?.[p], section)
    expect(keys.filter((k) => typeof get(k) !== "string" || !get(k))).toEqual([])
    expect((messages as unknown as { settings: { tabs: Record<string, string> } }).settings.tabs.serviceAccounts).toBeTruthy()
  })

  it("never name the gateway's engine", () => {
    for (const messages of [en, ptBR]) {
      const section = (messages as unknown as { settings: { serviceAccounts: unknown } }).settings.serviceAccounts
      expect(JSON.stringify(section ?? {})).not.toMatch(/apisix/i)
    }
  })
})

describe("service account edits and pending requests", () => {
  it("lets a write-only manager create without listing or opening accounts", async () => {
    vi.mocked(api.me).mockResolvedValue(me([WRITE, "routes:read"]))
    vi.mocked(api.listAssignableRoles).mockResolvedValue([roles[1]])
    vi.mocked(api.createServiceAccount).mockResolvedValue(account({ id: "new" }))
    render(<ServiceAccountsContent />)
    await screen.findByRole("button", { name: "newAccount" })
    await click("newAccount")
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("combobox", { name: "role" }))
    const readers = await screen.findByRole("option", { name: "readers" })
    await act(async () => { fireEvent.click(readers) })
    fireEvent.change(within(dialog).getByLabelText("username"), { target: { value: "tool" } })
    fireEvent.change(within(dialog).getByLabelText("displayName"), { target: { value: "Tool" } })
    await click("create", dialog)
    expect(api.createServiceAccount).toHaveBeenCalledTimes(1)
    expect(api.listServiceAccounts).not.toHaveBeenCalled()
    expect(api.getServiceAccount).not.toHaveBeenCalled()
    expect(api.listServiceAccountTokens).not.toHaveBeenCalled()
    expect(nav.replace).not.toHaveBeenCalled()
    expect(shown.success).toHaveBeenCalledWith("created")
    noPeopleOrRoles()
  })

  it("does not send an old role or old name after suspending with a draft", async () => {
    const remote = account({ role_id: "r2", role_name: "readers", display_name: "New name", status: "suspended" })
    vi.mocked(api.updateServiceAccount).mockResolvedValueOnce(remote).mockResolvedValueOnce({ ...remote, description: "mine" })
    await openAccount()
    fireEvent.change(screen.getByLabelText("description"), { target: { value: "mine" } })
    await click("suspend")
    await click("suspendConfirm", await screen.findByRole("alertdialog"))
    await click("save")
    expect(api.updateServiceAccount).toHaveBeenLastCalledWith("sa1", { description: "mine" })
  })

  it("adopts concurrent edits when the draft is clean on reactivation", async () => {
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ status: "suspended" }))
    vi.mocked(api.updateServiceAccount).mockResolvedValue(account({ description: "changed remotely" }))
    await openAccount()
    await click("reactivate")
    await click("reactivateConfirm", await screen.findByRole("alertdialog"))
    expect(screen.getByLabelText("description")).toHaveValue("changed remotely")
    expect(screen.getByRole("button", { name: "save" })).toBeDisabled()
  })

  it("keeps a deliberately selected role through a status change", async () => {
    vi.mocked(api.updateServiceAccount).mockResolvedValue(account({ status: "suspended" }))
    await openAccount()
    fireEvent.click(screen.getByRole("combobox", { name: "role" }))
    const readers = await screen.findByRole("option", { name: "readers" })
    await act(async () => { fireEvent.click(readers) })
    await click("suspend")
    await click("suspendConfirm", await screen.findByRole("alertdialog"))
    await click("save")
    expect(api.updateServiceAccount).toHaveBeenLastCalledWith("sa1", { role_id: "r2" })
  })

  it("prevents edits and conflicting actions while save is pending", async () => {
    let answer!: (a: ServiceAccount) => void
    vi.mocked(api.updateServiceAccount).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    await openAccount()
    fireEvent.change(screen.getByLabelText("description"), { target: { value: "first" } })
    await click("save")
    expect(screen.getByLabelText("description")).toBeDisabled()
    expect(screen.getByLabelText("displayName")).toBeDisabled()
    expect(screen.getByRole("combobox", { name: "role" })).toBeDisabled()
    expect(screen.getByRole("button", { name: "suspend" })).toBeDisabled()
    expect(screen.getByRole("button", { name: "newToken" })).toBeDisabled()
    await act(async () => answer(account({ description: "first" })))
    expect(screen.getByLabelText("description")).toBeEnabled()
  })

  it("keeps a token issued after a list request and merges the older rows", async () => {
    let answer!: (tokens: ApiToken[]) => void
    vi.mocked(api.listServiceAccountTokens).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    await openAccount()
    const store = useServiceAccountStore
    act(() => store.getState().issued({ ...token({ id: "new" }), token: SECRET }))
    await act(async () => answer([token({ status: "revoked" })]))
    expect(store.getState().tokens.map((item) => item.id)).toEqual(["new", "t1"])
    expect(JSON.stringify(store.getState())).not.toContain(SECRET)
    expect(screen.getByRole("button", { name: "retire" })).toBeDisabled()
  })

  it("shows the issued token and a retry after a failed list", async () => {
    vi.mocked(api.listServiceAccountTokens).mockRejectedValue(new Error("offline"))
    await openAccount()
    await screen.findByText("loadFailed")
    act(() => useServiceAccountStore.getState().issued({ ...token(), token: SECRET }))
    expect(screen.getByText("fogw_abcdefg…")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "retry" })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "retire" })).toBeDisabled()
  })

  it("refreshes tokens when retirement is refused after another manager issued one", async () => {
    vi.mocked(api.listServiceAccountTokens).mockResolvedValueOnce([]).mockResolvedValueOnce([token()])
    vi.mocked(api.retireServiceAccount).mockRejectedValue(new ApiError("live", 409, "TOKENS_ACTIVE"))
    await openAccount()
    await click("retire")
    await click("retireConfirm", await screen.findByRole("alertdialog"))
    expect(shown.error).toHaveBeenCalledWith("errors.tokensActive")
    expect(api.listServiceAccountTokens).toHaveBeenCalledTimes(2)
    expect(await screen.findByText("fogw_abcdefg…")).toBeInTheDocument()
  })

  it("stops a pending retirement confirmation once the list reports a live token", async () => {
    let answer!: (tokens: ApiToken[]) => void
    vi.mocked(api.listServiceAccountTokens).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    await openAccount()
    await click("retire")
    const dialog = await screen.findByRole("alertdialog")
    await act(async () => answer([token()]))
    expect(within(dialog).getByRole("button", { name: "retireConfirm" })).toBeDisabled()
    expect(within(dialog).getByText(/revokeTokensFirst/)).toBeInTheDocument()
  })

  it("handles an earlier server with no role permissions without crashing", async () => {
    vi.mocked(api.getServiceAccount).mockResolvedValue(account({ role_permissions: undefined }))
    await openAccount()
    await click("newToken")
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).queryAllByRole("checkbox")).toHaveLength(0)
    expect(within(dialog).getByRole("button", { name: "create" })).toBeDisabled()
  })

  it("does not mistake the roles endpoint for a service account", async () => {
    nav.params.set("account", "roles")
    vi.mocked(api.getServiceAccount).mockResolvedValue(roles as unknown as ServiceAccount)
    render(<ServiceAccountsContent />)
    expect(await screen.findByText("notFound")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "newToken" })).toBeNull()
  })
})
