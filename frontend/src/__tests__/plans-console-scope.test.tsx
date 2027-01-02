// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import ApiPlansPage from "@/app/(dashboard)/apis/[id]/plans/page"
import { DiffViewer, PromotionChanges } from "@/components/diff-viewer"
import { IssuedPlanKeyDialog } from "@/components/plans/issued-key-dialog"
import { EnvironmentScope } from "@/components/environment-scope"
import { api, ApiError } from "@/lib/api-client"
import { acknowledgeIssuedPlanKey, discardIssuedPlanKeys, issuedPlanKey, issuePlanKey } from "@/lib/issued-plan-keys"
import { useEnvironmentStore } from "@/stores/environment-store"
import { usePlansStore } from "@/stores/plans-store"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { Environment } from "@/types/environment"
import type { ApiAdhesion, Plan, PlanApplication, PlanKey, PlanSubscription } from "@/types/plans"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: {
      getApi: vi.fn(),
      listPlans: vi.fn(),
      closePlan: vi.fn(),
      publishPlan: vi.fn(),
      listPlanSubscriptions: vi.fn(),
      listPlanKeys: vi.fn(),
      issuePlanKey: vi.fn(),
      revokePlanKey: vi.fn(),
      getApiAdhesion: vi.fn(),
      adhereApi: vi.fn(),
      listPlanApplications: vi.fn(),
    },
  }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
const shown = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: shown.success, error: shown.error } }))
vi.mock("next/navigation", () => ({
  useParams: () => ({ id: "a1" }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  usePathname: () => "/apis/a1/plans",
  useSearchParams: () => new URLSearchParams(),
}))

const TOKEN = "fo_pk_" + "q".repeat(43)

const plan = (over: Partial<Plan> = {}): Plan => ({
  id: "p1", api_definition_id: "a1", slug: "gold", security: "api_key", status: "published", validation: "manual",
  name: "Gold", description: "", characteristics: [], position: 0, latest_revision: 1, version: 1,
  deployments: [], ...over,
})
const app: PlanApplication = { id: "app1", slug: "shop", name: "Shop", description: "", status: "active",
  owner_id: "u1", version: 1 }
const sub = (over: Partial<PlanSubscription> = {}): PlanSubscription => ({
  id: "s1", api_definition_id: "a1", plan_id: "p1", application_id: "app1", environment_id: "env-a",
  status: "accepted", version: 1, ...over,
})
const adhesion = (over: Partial<ApiAdhesion> = {}): ApiAdhesion => ({
  state: "none", target_revision: 0, waiting: [],
  environment: { adhered_apis: 0, offline_window_accepted: false, offline_window_seconds: null, not_ready: [] },
  ...over,
})
const key = (over: Partial<PlanKey> = {}): PlanKey => ({
  id: "k1", subscription_id: "s1", hint: "qqqq", created_at: "2026-12-01T00:00:00Z", expires_at: null,
  grace_until: null, replaced_by: null, revoked_at: null, ...over,
})
const env = (id: string, name: string): Environment => ({
  id, name, slug: id, description: "", color: "", sort_order: 0, is_default: false, metrics_url: "",
  created_at: "", updated_at: "",
})

function serve(o: { plans?: Plan[]; subs?: PlanSubscription[]; adhesion?: ApiAdhesion } = {}) {
  vi.mocked(api.getApi).mockResolvedValue({ id: "a1", name: "Orders" } as never)
  vi.mocked(api.listPlans).mockResolvedValue(o.plans ?? [plan()])
  vi.mocked(api.listPlanSubscriptions).mockResolvedValue(o.subs ?? [])
  vi.mocked(api.getApiAdhesion).mockResolvedValue(o.adhesion ?? adhesion())
  vi.mocked(api.listPlanApplications).mockResolvedValue([app])
  vi.mocked(api.listPlanKeys).mockResolvedValue([])
}

const click = async (el: HTMLElement) => {
  await act(async () => { fireEvent.click(el) })
}

beforeEach(() => {
  useEnvironmentStore.setState({ environments: [env("env-a", "Staging"), env("env-b", "Production")] })
  useEnvironmentStore.getState().setActiveEnvironment("env-a")
  usePlansStore.getState().reset()
  discardIssuedPlanKeys()
})
afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

describe("plans console: what an environment serves", () => {
  it("shows the revision available and the one this environment serves, apart", async () => {
    serve({ plans: [
      plan({ latest_revision: 3, deployments: [{ environment_id: "env-a", revision: 2 }, { environment_id: "env-b", revision: 3 }] }),
      plan({ id: "p2", slug: "silver", name: "Silver", latest_revision: 1, deployments: [{ environment_id: "env-b", revision: 1 }] }),
    ] })
    render(<ApiPlansPage />)
    const gold = (await screen.findByText("gold")).closest("tr") as HTMLElement
    expect(within(gold).getByTestId("available-revision").textContent).toBe("3")
    expect(within(gold).getByTestId("deployed-revision").textContent).toBe("2")
    const silver = screen.getByText("silver").closest("tr") as HTMLElement
    expect(within(silver).getByTestId("deployed-revision").textContent).toBe("plans.notDeployed")
    expect(screen.getByText("plans.publishHelp")).toBeTruthy()
  })

  it("closes a plan only once the operator confirms, naming the environments that serve it", async () => {
    serve({ plans: [plan({ deployments: [{ environment_id: "env-a", revision: 1 }, { environment_id: "env-b", revision: 1 }] })] })
    vi.mocked(api.closePlan).mockResolvedValue(plan({ status: "closed", version: 2 }))
    render(<ApiPlansPage />)
    const gold = (await screen.findByText("gold")).closest("tr") as HTMLElement
    await click(within(gold).getByRole("button", { name: "actions.close" }))
    expect(api.closePlan).not.toHaveBeenCalled()
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText("Staging")).toBeTruthy()
    expect(within(dialog).getByText("Production")).toBeTruthy()
    await click(within(dialog).getByRole("button", { name: "plans.confirmClose" }))
    expect(api.closePlan).toHaveBeenCalledWith("a1", "p1", 1)
  })
})

describe("plans console: keys", () => {
  const issue = async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.issuePlanKey).mockResolvedValue({ key: key(), token: TOKEN })
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    await click(await screen.findByRole("button", { name: "keys.issue" }))
    return screen.findByRole("dialog")
  }

  it("tells where a key was issued", async () => {
    const dialog = await issue()
    expect(within(dialog).getByDisplayValue(TOKEN)).toBeTruthy()
    expect(within(dialog).getByText(`keys.issuedIn ${JSON.stringify({ environment: "Staging" })}`)).toBeTruthy()
  })

  it("says the key was copied only once the clipboard took it", async () => {
    const writeText = vi.fn().mockRejectedValueOnce(new Error("denied")).mockResolvedValueOnce(undefined)
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true })
    const dialog = await issue()
    await click(within(dialog).getByRole("button", { name: "keys.copy" }))
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("keys.copyFailed"))
    expect(shown.success).not.toHaveBeenCalledWith("keys.copied")
    await click(within(dialog).getByRole("button", { name: "keys.copy" }))
    await waitFor(() => expect(shown.success).toHaveBeenCalledWith("keys.copied"))
    expect(writeText).toHaveBeenCalledWith(TOKEN)
  })

  it("forgets the key at the sign-out", async () => {
    await issue()
    await act(async () => { discardIssuedPlanKeys() })
    await waitFor(() => expect(screen.queryByDisplayValue(TOKEN)).toBeNull())
  })

  it("tells a key's state from its validity and its grace", async () => {
    const past = "2020-01-01T00:00:00Z"
    const future = "2999-01-01T00:00:00Z"
    serve({ subs: [sub()] })
    vi.mocked(api.listPlanKeys).mockResolvedValue([
      key({ id: "k1", hint: "k001" }),
      key({ id: "k2", hint: "k002", expires_at: past }),
      key({ id: "k3", hint: "k003", grace_until: future, replaced_by: "k1" }),
      key({ id: "k4", hint: "k004", grace_until: past, replaced_by: "k1" }),
      key({ id: "k5", hint: "k005", revoked_at: past }),
      key({ id: "k6", hint: "k006", expires_at: future }),
    ])
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "keys.manage" }))
    const dialog = await screen.findByRole("dialog")
    const state = async (hint: string) =>
      ((await within(dialog).findByText(`…${hint}`)).closest("tr") as HTMLElement).children[2].textContent
    expect(await state("k001")).toBe("keys.activeState")
    expect(await state("k002")).toBe("keys.expiredState")
    expect(await state("k003")).toContain("keys.graceState")
    expect(await state("k004")).toBe("keys.replacedState")
    expect(await state("k005")).toBe("keys.revokedState")
    expect(await state("k006")).toContain("keys.activeUntil")
  })
})

describe("plans console: each read belongs to its API and environment", () => {
  it("drops a read of A that answers after A → B → A", async () => {
    serve()
    const old = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(old.promise)
    const first = usePlansStore.getState().load("a1")
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    useEnvironmentStore.getState().setActiveEnvironment("env-a")
    vi.mocked(api.listPlans).mockResolvedValueOnce([plan({ name: "Fresh" })])
    await usePlansStore.getState().load("a1")
    old.resolve([plan({ name: "Stale" })])
    await first
    expect(usePlansStore.getState().plans.map((p) => p.name)).toEqual(["Fresh"])
  })

  it("clears the previous API's data at once, and drops its late answers", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().subscriptions).toHaveLength(1)
    const late = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(late.promise)
    const slow = usePlansStore.getState().subscriptionChanged("s1")
    const other = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(other.promise)
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([])
    const next = usePlansStore.getState().load("a2")
    expect(usePlansStore.getState().plans).toEqual([])
    expect(usePlansStore.getState().subscriptions).toEqual([])
    late.resolve([sub()])
    await slow
    other.resolve([plan({ id: "p9", api_definition_id: "a2" })])
    await next
    expect(usePlansStore.getState().subscriptions).toEqual([])
    expect(usePlansStore.getState().plans.map((p) => p.id)).toEqual(["p9"])
  })

  it("says which panel the role cannot read, and keeps the others", async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.listPlanApplications).mockRejectedValue(new ApiError("forbidden", 403))
    render(<ApiPlansPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
    expect(screen.getByText("subscriptions.applicationsForbidden")).toBeTruthy()
    expect(screen.getByRole("button", { name: "subscriptions.request" }).hasAttribute("disabled")).toBe(true)
    expect(screen.getByRole("button", { name: "keys.issue" })).toBeTruthy()
  })

  it("has the new texts in both languages", () => {
    for (const messages of [en, ptBR]) {
      const ns = (messages as Record<string, unknown>).apiPlans as Record<string, Record<string, string>>
      for (const k of ["plans.available", "plans.deployed", "plans.notDeployed", "plans.publishHelp",
        "plans.closeTitle", "plans.closeDescription", "plans.closeNowhere", "plans.confirmClose",
        "keys.issuedIn", "keys.copyFailed", "keys.expiredState", "keys.replacedState", "keys.activeUntil",
        "subscriptions.applicationsForbidden", "subscriptions.forbidden", "plans.forbidden"]) {
        const [group, leaf] = k.split(".")
        expect(typeof ns[group]?.[leaf], k).toBe("string")
      }
    }
  })
})

describe("review d8df971: plan changes in the console", () => {
  it("renders a promotion where only the plan revision changed", () => {
    const id = "00000000-0000-4000-8000-000000000011"
    const diff = {
      added: [], removed: [], changed: [],
      plans: { mode: { from: "plans", to: "plans" }, revisions: [{ plan_id: id, from: 1, to: 2 }] },
    }
    const view = render(<DiffViewer diff={diff} />)
    const text = view.container.textContent ?? ""
    expect(text).toContain(id)
    expect(text).not.toContain("No differences found")
  })

  it("refreshes the revision served after a successful adhesion", async () => {
    serve()
    vi.mocked(api.adhereApi).mockResolvedValueOnce(adhesion({ state: "transition", activated: true }))
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    expect((await screen.findByTestId("deployed-revision")).textContent).toBe("plans.notDeployed")
    vi.mocked(api.listPlans).mockResolvedValue([plan({ deployments: [{ environment_id: "env-a", revision: 1 }] })])
    await click(screen.getByRole("button", { name: "adhesion.activate" }))
    await click(await screen.findByRole("checkbox", { name: "adhesion.retired" }))
    await click(screen.getByRole("button", { name: "adhesion.confirm" }))
    expect(api.adhereApi).toHaveBeenCalledOnce()
    expect(usePlansStore.getState().adhesion?.state).toBe("transition")
    expect(screen.getByTestId("deployed-revision").textContent).toBe("1")
  })

  it("keeps the current key visible until it is acknowledged if two replies arrive", async () => {
    serve({ subs: [sub(), sub({ id: "s2", application_id: "app2" })] })
    const first = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    const second = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    const actions = await screen.findAllByRole("button", { name: "keys.issue" })
    await click(actions[0])
    await click(actions[1])
    await act(async () => { first.resolve({ key: key(), token: "fixture-1" }) })
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    await act(async () => { second.resolve({ key: key({ subscription_id: "s2" }), token: "fixture-2" }) })
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    await click(screen.getByRole("button", { name: "keys.done" }))
    if (vi.mocked(api.issuePlanKey).mock.calls.length === 2) {
      expect(issuedPlanKey()?.subscriptionId).toBe("s2")
    }
  })

  it("ignores a reply to an issuance started before session cleanup", async () => {
    const pending = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(pending.promise)
    const issuing = issuePlanKey("s1", 1, false)
    discardIssuedPlanKeys()
    pending.resolve({ key: key(), token: "fixture" })
    await issuing.catch(() => undefined)
    expect(issuedPlanKey()?.subscriptionId).toBeUndefined()
  })
})

describe("plans console: what the operator confirms", () => {
  it("closes with the version the operator confirmed, and asks again when the plan moved", async () => {
    serve({ plans: [plan({ version: 1, deployments: [{ environment_id: "env-a", revision: 1 }] })] })
    render(<ApiPlansPage />)
    const gold = (await screen.findByText("gold")).closest("tr") as HTMLElement
    await click(within(gold).getByRole("button", { name: "actions.close" }))
    // The list moves while the dialog is open: the dialog keeps what it showed.
    await act(async () => {
      usePlansStore.setState({ plans: [plan({ version: 2, deployments: [
        { environment_id: "env-a", revision: 1 }, { environment_id: "env-b", revision: 1 }] })] })
    })
    let dialog = await screen.findByRole("dialog")
    expect(within(dialog).queryByText("Production")).toBeNull()
    vi.mocked(api.closePlan).mockRejectedValueOnce(new ApiError("precondition failed", 412))
    vi.mocked(api.listPlans).mockResolvedValue([plan({ version: 3, deployments: [
      { environment_id: "env-a", revision: 1 }, { environment_id: "env-b", revision: 1 }] })])
    await click(within(dialog).getByRole("button", { name: "plans.confirmClose" }))
    expect(api.closePlan).toHaveBeenLastCalledWith("a1", "p1", 1)
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith("plans.closeChanged"))
    dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText("Production")).toBeTruthy()
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 4, deployments: [] }))
    await click(within(dialog).getByRole("button", { name: "plans.confirmClose" }))
    expect(api.closePlan).toHaveBeenLastCalledWith("a1", "p1", 3)
  })

  it("says the revision served could not be read again after an adhesion", async () => {
    serve()
    vi.mocked(api.adhereApi).mockResolvedValueOnce(adhesion({ state: "transition", activated: true }))
    render(<ApiPlansPage />)
    await screen.findByText("gold")
    vi.mocked(api.listPlans).mockRejectedValueOnce(new Error("unavailable"))
    await act(async () => {
      await usePlansStore.getState().adhere({ unlisted_nodes_retired: true, offline_window_seconds: 900 })
    })
    expect(usePlansStore.getState().adhesion?.state).toBe("transition")
    expect(await screen.findByText("plans.stale")).toBeTruthy()
  })
})

describe("plans console: a promotion's plan changes", () => {
  const id1 = "00000000-0000-4000-8000-000000000021"
  const id2 = "00000000-0000-4000-8000-000000000022"
  const text = (diff: Parameters<typeof DiffViewer>[0]["diff"]) =>
    render(<DiffViewer diff={diff} />).container.textContent ?? ""

  it("shows the definition and the plans together", () => {
    const shownText = text({
      changed: [{ path: "flows[0].name", old_value: "a", new_value: "b" }],
      plans: {
        mode: { from: "legacy", to: "plans" },
        settings: { from: { key_header: "apikey", filter: null }, to: { key_header: "x-key" } },
        revisions: [{ plan_id: id1, from: null, to: 1 }, { plan_id: id2, from: 2, to: null }],
      },
    })
    expect(shownText).toContain("flows[0].name")
    expect(shownText).toContain("plans.modes.legacy")
    expect(shownText).toContain("plans.modes.plans")
    expect(shownText).toContain("key_header")
    expect(shownText).toContain("x-key")
    expect(shownText).toContain("filter")
    expect(shownText).toContain("plans.absent")
    expect(shownText).toContain(`plans.added ${JSON.stringify({ revision: 1 })}`)
    expect(shownText).toContain(`plans.removed ${JSON.stringify({ revision: 2 })}`)
    expect(shownText).not.toContain("noDifferences")
  })

  it("keeps an older promotion without plans as it was, and says when nothing changes", () => {
    expect(text({ changed: [{ path: "name", old_value: "a", new_value: "b" }] })).not.toContain("plans.title")
    expect(text({ plans: { mode: { from: "plans", to: "plans" }, revisions: [] } })).toContain("noDifferences")
  })
})

describe("plans console: keys issued one after another", () => {
  it("shows each reply once, in the order it arrived", async () => {
    const first = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    const second = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    const a = issuePlanKey("s1", 1, false)
    const b = issuePlanKey("s2", 1, false)
    second.resolve({ key: key({ subscription_id: "s2" }), token: "fixture-2" })
    await b
    first.resolve({ key: key(), token: "fixture-1" })
    await a
    expect(issuedPlanKey()?.subscriptionId).toBe("s2")
    acknowledgeIssuedPlanKey()
    expect(issuedPlanKey()?.subscriptionId).toBe("s1")
    acknowledgeIssuedPlanKey()
    expect(issuedPlanKey()).toBeNull()
  })

  it("ends every issuance of the session at the sign-out, even with none shown", async () => {
    const pending = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(pending.promise)
    const issuing = issuePlanKey("s1", 1, false)
    discardIssuedPlanKeys()
    pending.resolve({ key: key(), token: "fixture" })
    await issuing
    expect(issuedPlanKey()).toBeNull()
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key({ subscription_id: "s3" }), token: "fixture-3" })
    await issuePlanKey("s3", 1, false)
    expect(issuedPlanKey()?.subscriptionId).toBe("s3")
  })

  it("has the texts in both languages", () => {
    for (const messages of [en, ptBR]) {
      const root = messages as Record<string, Record<string, unknown>>
      const promotions = root.promotions as Record<string, unknown>
      expect(typeof promotions.noDifferences).toBe("string")
      const plans = promotions.plans as Record<string, unknown>
      for (const k of ["title", "mode", "settings", "revisions", "absent", "added", "removed", "changed"]) {
        expect(typeof plans[k], k).toBe("string")
      }
      for (const m of ["plans", "legacy", "unknown"]) {
        expect(typeof (plans.modes as Record<string, unknown>)[m], m).toBe("string")
      }
      const apiPlans = root.apiPlans as Record<string, Record<string, string>>
      expect(typeof apiPlans.plans.closeChanged).toBe("string")
      expect(typeof apiPlans.plans.stale).toBe("string")
    }
  })
})

describe("review db8a6c4: close, issued keys and overlapping reads", () => {
  it("reports a successful close even if this role cannot list subscriptions", async () => {
    serve()
    vi.mocked(api.listPlanSubscriptions).mockRejectedValue(new ApiError("forbidden", 403))
    vi.mocked(api.closePlan).mockResolvedValue(plan({ status: "closed", version: 2 }))
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "actions.close" }))
    await click(await screen.findByRole("button", { name: "plans.confirmClose" }))
    expect(api.closePlan).toHaveBeenCalledOnce()
    expect(usePlansStore.getState().plans[0].status).toBe("closed")
    expect.soft(shown.success).toHaveBeenCalledWith("toasts.close")
    expect.soft(shown.error).not.toHaveBeenCalledWith("forbidden")
    expect(screen.queryByRole("button", { name: "plans.confirmClose" }) === null).toBe(true)
  })

  it("identifies the recipient of each queued key when replies arrive in reverse order", async () => {
    serve({ subs: [sub(), sub({ id: "s2", application_id: "app2" })] })
    vi.mocked(api.listPlanApplications).mockResolvedValue([app, { ...app, id: "app2", name: "Billing", slug: "billing" }])
    const first = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    const second = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    const actions = await screen.findAllByRole("button", { name: "keys.issue" })
    await click(actions[0])
    await click(actions[1])
    await act(async () => { second.resolve({ key: key({ subscription_id: "s2" }), token: "fixture-b" }) })
    await act(async () => { first.resolve({ key: key(), token: "fixture-a" }) })
    let dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue("fixture-b")).toBeTruthy()
    expect.soft(dialog.textContent).toMatch(/Billing|app2|s2/)
    await click(within(dialog).getByRole("button", { name: "keys.done" }))
    dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue("fixture-a")).toBeTruthy()
    expect(dialog.textContent).toMatch(/Shop|app1|s1/)
  })

  it("keeps the adhesion and revision when an older read finishes in the same environment", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    // A remount starts a load while the already-read panels remain interactive.
    const slow = Promise.withResolvers<PlanApplication[]>()
    vi.mocked(api.listPlanApplications).mockReturnValueOnce(slow.promise)
    const earlier = usePlansStore.getState().load("a1")
    vi.mocked(api.adhereApi).mockResolvedValueOnce(adhesion({ state: "transition", activated: true }))
    vi.mocked(api.listPlans).mockResolvedValueOnce([plan({ version: 2, deployments: [{ environment_id: "env-a", revision: 1 }] })])
    await usePlansStore.getState().adhere({ unlisted_nodes_retired: true, offline_window_seconds: 900 })
    expect(usePlansStore.getState().plans[0].version).toBe(2)
    slow.resolve([app])
    await earlier
    const state = usePlansStore.getState()
    expect({ version: state.plans[0].version, state: state.adhesion?.state, loading: state.loading })
      .toEqual({ version: 2, state: "transition", loading: false })
  })
})

describe("plans console: who a key is for, closes and reads that overlap", () => {
  it("keeps the recipient read when the key was asked, even if the page left the API", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const pending = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(pending.promise)
    const issuing = issuePlanKey("s1", 1, false)
    usePlansStore.getState().reset()
    pending.resolve({ key: key(), token: "fixture" })
    await issuing
    expect(issuedPlanKey()).toMatchObject({ subscriptionId: "s1", applicationId: "app1", applicationName: "Shop" })
    const text = render(<IssuedPlanKeyDialog />).baseElement.textContent ?? ""
    expect(text).toContain("Shop")
    expect(text).toContain("s1")
  })

  it("names the subscription and application by ID when their names were not read", async () => {
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key({ subscription_id: "s9" }), token: "fixture" })
    await issuePlanKey("s9", 1, false)
    expect(issuedPlanKey()).toMatchObject({ subscriptionId: "s9", applicationId: null, applicationName: null })
    const text = render(<IssuedPlanKeyDialog />).baseElement.textContent ?? ""
    expect(text).toContain("s9")
  })

  it("counts a close as done when the subscriptions cannot be read again, and marks that panel", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    vi.mocked(api.closePlan).mockResolvedValue(plan({ status: "closed", version: 2 }))
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("boom", 500))
    await expect(usePlansStore.getState().planAction("p1", "close", 1)).resolves.toMatchObject({ status: "closed" })
    const state = usePlansStore.getState()
    expect(state.plans[0].status).toBe("closed")
    expect(state.errors.subscriptions).toBe("failed")
    expect(state.subscriptions).toEqual([])
    expect(state.failed).toBe(true)
  })

  it("still asks again when the plan moved before the close", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    vi.mocked(api.closePlan).mockRejectedValue(new ApiError("moved", 412))
    await expect(usePlansStore.getState().planAction("p1", "close", 1)).rejects.toMatchObject({ status: 412 })
  })

  it("keeps a plan changed meanwhile when an older read finishes", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(slow.promise)
    const earlier = usePlansStore.getState().load("a1")
    vi.mocked(api.publishPlan).mockResolvedValueOnce(plan({ version: 3 }))
    await usePlansStore.getState().planAction("p1", "publish", 1)
    slow.resolve([sub()])
    await earlier
    const state = usePlansStore.getState()
    expect(state.plans[0].version).toBe(3)
    expect(state.subscriptions.map((x) => x.id)).toEqual(["s1"])
    expect(state.loading).toBe(false)
  })

  it("lets the latest of two reads win, as before", async () => {
    serve()
    const slow = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(slow.promise)
    const earlier = usePlansStore.getState().load("a1")
    vi.mocked(api.listPlans).mockResolvedValueOnce([plan({ version: 5 })])
    await usePlansStore.getState().load("a1")
    slow.resolve([plan({ version: 4 })])
    await earlier
    expect(usePlansStore.getState().plans[0].version).toBe(5)
    expect(usePlansStore.getState().loading).toBe(false)
  })
})

describe("plans console: a promotion to an environment without the API", () => {
  const id1 = "00000000-0000-4000-8000-000000000031"
  const text = (diff: Parameters<typeof PromotionChanges>[0]["diff"]) =>
    render(<PromotionChanges diff={diff} />).container.textContent ?? ""

  it("says the target has no deployment and lists every plan it will serve", () => {
    const shownText = text({ target_absent: true, plans: {
      mode: { from: "none", to: "plans" }, revisions: [{ plan_id: id1, from: null, to: 2 }] } })
    expect(shownText).toContain("targetAbsent")
    expect(shownText).toContain("plans.modes.none")
    expect(shownText).toContain(id1)
    expect(shownText).toContain(`plans.added ${JSON.stringify({ revision: 2 })}`)
    expect(shownText).not.toContain("noPreviousDeployment")
  })

  it("keeps the older notice for a promotion that recorded no changes", () => {
    expect(text(undefined)).toContain("noPreviousDeployment")
    expect(text({ changed: [{ path: "name", old_value: "a", new_value: "b" }] })).toContain("name")
  })

  it("has the new texts in both languages", () => {
    for (const messages of [en, ptBR]) {
      const root = messages as Record<string, Record<string, unknown>>
      const promotions = root.promotions as Record<string, unknown>
      expect(typeof promotions.targetAbsent).toBe("string")
      expect(typeof promotions.reviewStale).toBe("string")
      expect(typeof ((promotions.plans as Record<string, unknown>).modes as Record<string, unknown>).none).toBe("string")
      const apiPlans = root.apiPlans as Record<string, Record<string, string>>
      expect(typeof apiPlans.keys.issuedFor).toBe("string")
    }
  })
})

describe("review d7c1aae: panel refreshes in the same scope", () => {
  it("does not resurrect an accepted subscription when a key refresh finishes after close", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(slow.promise)
      .mockResolvedValueOnce([sub({ status: "closed", version: 3 })])
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    const refresh = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().planAction("p1", "close", 1)
    expect(usePlansStore.getState().subscriptions[0].status).toBe("closed")
    slow.resolve([sub({ status: "accepted", version: 2 })])
    await refresh
    expect(usePlansStore.getState().subscriptions[0]).toMatchObject({ status: "closed", version: 3 })
  })

  it("keeps a plan closed when a slower post-adhesion refresh finishes", async () => {
    const stable = plan({ version: 2, deployments: [{ environment_id: "env-a", revision: 1 }] })
    const active = adhesion({ state: "active", target_revision: 1, environment: {
      adhered_apis: 1, offline_window_accepted: true, offline_window_seconds: 900, not_ready: [],
    } })
    serve({ plans: [stable], adhesion: active })
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<Plan[]>()
    vi.mocked(api.adhereApi).mockResolvedValueOnce({ ...active, state: "transition", target_revision: 2 })
    vi.mocked(api.listPlans).mockReturnValueOnce(slow.promise)
    const earlier = usePlansStore.getState().adhere({})
    await waitFor(() => expect(api.listPlans).toHaveBeenCalledTimes(2))
    // Redeploying the same pair kept this plan’s version.
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 3 }))
    await usePlansStore.getState().planAction("p1", "close", 2)
    expect(usePlansStore.getState().plans[0].status).toBe("closed")
    slow.resolve([stable])
    await earlier
    expect(usePlansStore.getState().plans[0]).toMatchObject({ status: "closed", version: 3 })
  })
})

describe("plans console: the page across sessions", () => {
  const otherTab = (key: string, oldValue: string | null, newValue: string | null) =>
    act(async () => { window.dispatchEvent(new StorageEvent("storage", { key, oldValue, newValue })) })

  it("reads the page again, as the new session, when another tab signs in", async () => {
    serve()
    render(<ApiPlansPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
    vi.mocked(api.listPlans).mockResolvedValue([plan({ id: "p9", slug: "platinum", name: "Platinum" })])
    await otherTab("session_id", "A", "B")
    expect(screen.queryByText("gold")).toBeNull()
    expect(await screen.findByText("platinum")).toBeTruthy()
  })

  it("clears the page without reading it again when another tab signs out", async () => {
    serve()
    render(<ApiPlansPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
    const reads = vi.mocked(api.listPlans).mock.calls.length
    await otherTab("access_token", "A", null)
    expect(screen.queryByText("gold")).toBeNull()
    expect(usePlansStore.getState().plans).toEqual([])
    expect(vi.mocked(api.listPlans).mock.calls.length).toBe(reads)
  })

  it("keeps a close when an earlier reload of the plans fails after it", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(slow.promise)
    const reloading = usePlansStore.getState().reloadPlans()
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    await usePlansStore.getState().planAction("p1", "close", 1)
    slow.reject(new ApiError("boom", 500))
    await reloading
    const state = usePlansStore.getState()
    expect(state.plans[0]).toMatchObject({ status: "closed", version: 2 })
    expect(state.plansStale).toBe(false)
  })

  it("keeps the subscriptions read after a close when an earlier read of them fails", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(slow.promise)
      .mockResolvedValueOnce([sub({ status: "closed", version: 3 })])
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    const refresh = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().planAction("p1", "close", 1)
    slow.reject(new ApiError("boom", 500))
    await expect(refresh).resolves.toBeUndefined()
    const state = usePlansStore.getState()
    expect(state.subscriptions[0]).toMatchObject({ status: "closed", version: 3 })
    expect(state.errors.subscriptions).toBeUndefined()
  })
})

describe("review 8f61bfe: session and overlapping panels", () => {
  it("does not show the last session's API name when the next lookup is forbidden", async () => {
    serve()
    render(<ApiPlansPage />)
    expect(await screen.findByText(/titleOf.*Orders/)).toBeTruthy()
    vi.mocked(api.getApi).mockRejectedValue(new ApiError("forbidden", 403))
    vi.mocked(api.listPlans).mockRejectedValue(new ApiError("forbidden", 403))
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: "session_id", oldValue: "A", newValue: "B" }))
    })
    expect(await screen.findByText("plans.forbidden")).toBeTruthy()
    expect(screen.queryByText(/titleOf.*Orders/)).toBeNull()
  })

  it("does not fill the page title from a lookup that finished after sign-out", async () => {
    serve()
    const lookup = Promise.withResolvers<Awaited<ReturnType<typeof api.getApi>>>()
    vi.mocked(api.getApi).mockReturnValueOnce(lookup.promise)
    render(<ApiPlansPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: "access_token", oldValue: "A", newValue: null }))
    })
    expect(screen.queryByText("gold")).toBeNull()
    await act(async () => { lookup.resolve({ id: "a1", name: "Orders" } as never) })
    expect(screen.queryByText(/titleOf.*Orders/)).toBeNull()
  })

  it("keeps a post-close refusal visible when a warm page's earlier read succeeds late", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    // Reopening the same API shows the loaded page during its next full read.
    const slow = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(slow.promise)
      .mockRejectedValueOnce(new ApiError("forbidden", 403))
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    render(<ApiPlansPage />)
    await waitFor(() => expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(2))
    await click(await screen.findByRole("button", { name: "actions.close" }))
    await click(await screen.findByRole("button", { name: "plans.confirmClose" }))
    expect(await screen.findByText("subscriptions.forbidden")).toBeTruthy()
    expect(usePlansStore.getState().subscriptions).toEqual([])
    await act(async () => { slow.resolve([sub()]) })
    expect(usePlansStore.getState().plans[0].status).toBe("closed")
    expect.soft(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect.soft(usePlansStore.getState().subscriptions).toEqual([])
    expect.soft(screen.queryByRole("button", { name: "keys.issue" })).toBeNull()
  })

  it("does not replace a newer full read with a late partial read of the same API", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const slow = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(slow.promise)
      .mockResolvedValueOnce([sub({ status: "closed", version: 3 })])
    const old = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().subscriptions[0]).toMatchObject({ status: "closed", version: 3 })
    slow.resolve([sub({ status: "accepted", version: 2 })])
    await old
    expect(usePlansStore.getState().subscriptions[0]).toMatchObject({ status: "closed", version: 3 })
  })
})

it("review 8f61bfe: a delayed publish reply must not remove the newer deployment already read", async () => {
  serve({ plans: [plan({ status: "staging", latest_revision: null })] })
  await usePlansStore.getState().load("a1")
  const published = Promise.withResolvers<Plan>()
  vi.mocked(api.publishPlan).mockReturnValueOnce(published.promise)
  const action = usePlansStore.getState().planAction("p1", "publish", 1)
  // The publication committed and a deployment followed before the reply arrived.
  const deployed = plan({ version: 3, deployments: [{ environment_id: "env-a", revision: 1 }] })
  vi.mocked(api.listPlans).mockResolvedValueOnce([deployed])
  await usePlansStore.getState().reloadPlans()
  expect(usePlansStore.getState().plans[0]).toEqual(deployed)
  published.resolve(plan({ version: 2 }))
  await action
  expect(usePlansStore.getState().plans[0]).toEqual(deployed)
})

describe("plans console: a session ended elsewhere", () => {
  const otherTab = (key: string, oldValue: string | null, newValue: string | null) =>
    act(async () => { window.dispatchEvent(new StorageEvent("storage", { key, oldValue, newValue })) })

  it("says the session ended, links to the sign-in, and reads nothing until a new one", async () => {
    serve()
    render(<ApiPlansPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
    const reads = vi.mocked(api.listPlans).mock.calls.length
    await otherTab("session_id", "A", null)
    expect(screen.getByText("sessionEnded")).toBeTruthy()
    expect(screen.getByRole("link", { name: "signInAgain" }).getAttribute("href")).toBe("/login")
    expect(vi.mocked(api.listPlans).mock.calls.length).toBe(reads)
    // Another tab signs in again: the page is back, read as that session.
    vi.mocked(api.listPlans).mockResolvedValue([plan({ id: "p9", slug: "platinum", name: "Platinum" })])
    await otherTab("session_id", null, "C")
    expect(screen.queryByText("sessionEnded")).toBeNull()
    expect(await screen.findByText("platinum")).toBeTruthy()
  })

  it("still takes a newer reply to a write over the one shown", async () => {
    serve({ plans: [plan({ status: "staging", latest_revision: null })] })
    await usePlansStore.getState().load("a1")
    vi.mocked(api.publishPlan).mockResolvedValueOnce(plan({ version: 2 }))
    await usePlansStore.getState().planAction("p1", "publish", 1)
    expect(usePlansStore.getState().plans[0]).toMatchObject({ status: "published", version: 2 })
  })

  it("has the texts in both languages", () => {
    for (const messages of [en, ptBR]) {
      const common = (messages as Record<string, Record<string, unknown>>).common
      expect(typeof common.sessionEnded).toBe("string")
      expect(typeof common.signInAgain).toBe("string")
    }
  })
})

describe("review 457dec7: full and partial reads share the order of refusals", () => {
  it("keeps a post-close 403 when the old full read finishes while the new read is pending", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const initial = Promise.withResolvers<PlanSubscription[]>()
    const after = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(initial.promise).mockReturnValueOnce(after.promise)
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    render(<ApiPlansPage />)
    await waitFor(() => expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(2))
    await click(await screen.findByRole("button", { name: "actions.close" }))
    await click(await screen.findByRole("button", { name: "plans.confirmClose" }))
    await waitFor(() => expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(3))
    await act(async () => { initial.resolve([sub()]) })
    await act(async () => { after.reject(new ApiError("forbidden", 403)) })
    expect(shown.success).toHaveBeenCalledWith("toasts.close")
    expect(usePlansStore.getState().plans[0].status).toBe("closed")
    expect.soft(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect.soft(usePlansStore.getState().subscriptions).toEqual([])
    expect.soft(screen.queryByRole("button", { name: "keys.issue" })).toBeNull()
    expect.soft(screen.queryByText("subscriptions.forbidden")).toBeTruthy()
  })

  it("keeps a newer full-read 403 over an older successful post-close list", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const older = Promise.withResolvers<PlanSubscription[]>()
    const closed = plan({ status: "closed", version: 2 })
    vi.mocked(api.closePlan).mockResolvedValueOnce(closed)
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(older.promise)
      .mockRejectedValueOnce(new ApiError("forbidden", 403))
    const closing = usePlansStore.getState().planAction("p1", "close", 1)
    await waitFor(() => expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(2))
    vi.mocked(api.listPlans).mockResolvedValueOnce([closed])
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    older.resolve([sub({ status: "closed", version: 2 })])
    await closing
    expect.soft(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect.soft(usePlansStore.getState().subscriptions).toEqual([])
    expect.soft(usePlansStore.getState().failed).toBe(true)
  })

  it("keeps a newer full-read 403 over an older successful plans reload and recovers on a fresh read", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(old.promise).mockRejectedValueOnce(new ApiError("forbidden", 403))
    const earlier = usePlansStore.getState().reloadPlans()
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().errors.plans).toBe("forbidden")
    old.resolve([plan()])
    await earlier
    expect.soft(usePlansStore.getState().errors.plans).toBe("forbidden")
    expect.soft(usePlansStore.getState().plans).toEqual([])
    await usePlansStore.getState().reloadPlans()
    expect(usePlansStore.getState().errors.plans).toBeUndefined()
    expect(usePlansStore.getState().plans.map(p => p.id)).toEqual(["p1"])
  })

  it("keeps a panel empty when a pre-refusal key refresh finishes after a full-read 403", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(old.promise)
      .mockRejectedValueOnce(new ApiError("forbidden", 403))
    const earlier = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    old.resolve([sub({ version: 2 })])
    await earlier
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect(usePlansStore.getState().subscriptions).toEqual([])
  })

  it("honors the latest full-read 403 when a prior key refresh finishes during it", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<PlanSubscription[]>()
    const fresh = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(old.promise).mockReturnValueOnce(fresh.promise)
    const partial = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    const full = usePlansStore.getState().load("a1")
    old.resolve([sub({ version: 2 })])
    await partial
    fresh.reject(new ApiError("forbidden", 403))
    await full
    expect.soft(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect.soft(usePlansStore.getState().subscriptions).toEqual([])
  })

  it("lets a post-close read started after a full-read refusal clear it", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ status: "closed", version: 2 })])
    await usePlansStore.getState().planAction("p1", "close", 1)
    expect(usePlansStore.getState().errors.subscriptions).toBeUndefined()
    expect(usePlansStore.getState().subscriptions[0]).toMatchObject({ status: "closed", version: 2 })
  })

  it("keeps the highest version across two successful overlapping reads", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const delayed = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(delayed.promise)
      .mockResolvedValueOnce([sub({ version: 2 })])
    const partial = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().load("a1")
    delayed.resolve([sub({ status: "closed", version: 3 })])
    await partial
    expect(usePlansStore.getState().subscriptions[0]).toMatchObject({ status: "closed", version: 3 })
  })
})

describe("plans console: a refusal orders the reads of its panel alone", () => {
  it("commits a refusal of the plans even when a write changed them while they were read", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    const refused = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(refused.promise)
    const loading = usePlansStore.getState().load("a1")
    vi.mocked(api.publishPlan).mockResolvedValueOnce(plan({ version: 2 }))
    await usePlansStore.getState().planAction("p1", "publish", 1)
    refused.reject(new ApiError("forbidden", 403))
    await loading
    expect(usePlansStore.getState().errors.plans).toBe("forbidden")
    expect(usePlansStore.getState().plans).toEqual([])
  })

  it("drops a key refresh started before a post-close refusal", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(old.promise)
      .mockRejectedValueOnce(new ApiError("forbidden", 403))
    const refresh = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    vi.mocked(api.closePlan).mockResolvedValueOnce(plan({ status: "closed", version: 2 }))
    await usePlansStore.getState().planAction("p1", "close", 1)
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    old.resolve([sub({ version: 2 })])
    await refresh
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect(usePlansStore.getState().subscriptions).toEqual([])
    expect(usePlansStore.getState().plans[0]).toMatchObject({ status: "closed", version: 2 })
  })

  it("keeps the plans an older reload reads when the subscriptions are refused", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(old.promise)
    const reloading = usePlansStore.getState().reloadPlans()
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await usePlansStore.getState().load("a1")
    old.resolve([plan({ version: 3 })])
    await reloading
    const state = usePlansStore.getState()
    expect(state.errors.subscriptions).toBe("forbidden")
    expect(state.errors.plans).toBeUndefined()
    expect(state.plans[0]).toMatchObject({ version: 3 })
    expect(state.applications.map((a) => a.id)).toEqual(["app1"])
  })
})

describe("review 54cb4af: the revision after adhesion", () => {
  for (const first of ["full", "reload"]) {
    it("keeps the stale warning when an earlier page read overlaps a failed post-adhesion read: " + first + " finishes first", async () => {
      serve()
      await usePlansStore.getState().load("a1")
      const full = Promise.withResolvers<Plan[]>()
      const reload = Promise.withResolvers<Plan[]>()
      vi.mocked(api.listPlans).mockReturnValueOnce(full.promise).mockReturnValueOnce(reload.promise)
      vi.mocked(api.adhereApi).mockResolvedValueOnce(adhesion({ state: "transition", activated: true, target_revision: 1 }))
      render(<ApiPlansPage />)
      await waitFor(() => expect(api.listPlans).toHaveBeenCalledTimes(2))
      await click(screen.getByRole("button", { name: "adhesion.activate" }))
      await click(await screen.findByRole("checkbox", { name: "adhesion.retired" }))
      await click(screen.getByRole("button", { name: "adhesion.confirm" }))
      await waitFor(() => expect(api.listPlans).toHaveBeenCalledTimes(3))
      const finishFull = () => act(async () => { full.resolve([plan()]) })
      const failReload = () => act(async () => { reload.reject(new ApiError("unavailable", 503)) })
      if (first === "reload") {
        await failReload()
        expect(screen.queryByText("plans.stale")).toBeTruthy()
        await finishFull()
      } else {
        await finishFull()
        await failReload()
      }
      expect(shown.success).toHaveBeenCalledWith("adhesion.activated")
      expect(usePlansStore.getState().adhesion?.state).toBe("transition")
      expect(screen.getByTestId("deployed-revision").textContent).toBe("plans.notDeployed")
      expect.soft(usePlansStore.getState().plansStale).toBe(true)
      expect.soft(screen.queryByText("plans.stale")).toBeTruthy()
      const current = plan({ version: 2, deployments: [{ environment_id: "env-a", revision: 1 }] })
      vi.mocked(api.listPlans).mockResolvedValueOnce([current])
      await act(async () => { await usePlansStore.getState().reloadPlans() })
      expect(screen.getByTestId("deployed-revision").textContent).toBe("1")
      expect(screen.queryByText("plans.stale")).toBeNull()
    })
  }

  it("does not mark a newer successful list stale when the earlier reload fails", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(old.promise).mockResolvedValueOnce([plan({ version: 2 })])
    const earlier = usePlansStore.getState().reloadPlans()
    await usePlansStore.getState().load("a1")
    old.reject(new ApiError("unavailable", 503))
    await earlier
    expect(usePlansStore.getState().plans[0].version).toBe(2)
    expect(usePlansStore.getState().plansStale).toBe(false)
  })
})

describe("review 54cb4af: permission errors on partial reads", () => {
  it("keeps an issued key available once but empties the subscriptions when their refresh returns 403", async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key(), token: TOKEN })
    render(<ApiPlansPage />)
    const button = await screen.findByRole("button", { name: "keys.issue" })
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await click(button)
    expect(api.issuePlanKey).toHaveBeenCalledOnce()
    expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(2)
    expect(!!issuedPlanKey()).toBe(true)
    await click(await screen.findByRole("button", { name: "keys.done" }))
    expect(issuedPlanKey()).toBeNull()
    expect.soft(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect.soft(usePlansStore.getState().subscriptions).toEqual([])
    expect.soft(screen.queryByText("subscriptions.forbidden")).toBeTruthy()
    expect.soft(screen.queryByRole("button", { name: "keys.issue" })).toBeNull()
    expect(screen.getByText("gold")).toBeTruthy()
  })

  it("does not ask to close the same outdated plan when the 412 refresh returns 403", async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.closePlan).mockRejectedValueOnce(new ApiError("changed", 412))
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "actions.close" }))
    vi.mocked(api.listPlans).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await click(await screen.findByRole("button", { name: "plans.confirmClose" }))
    expect(api.closePlan).toHaveBeenCalledWith("a1", "p1", 1)
    expect(api.listPlans).toHaveBeenCalledTimes(2)
    expect.soft(usePlansStore.getState().errors.plans).toBe("forbidden")
    expect.soft(usePlansStore.getState().plans).toEqual([])
    expect.soft(screen.queryByText("plans.forbidden")).toBeTruthy()
    expect.soft(screen.queryByRole("button", { name: "plans.confirmClose" })).toBeNull()
    expect(usePlansStore.getState().subscriptions.map(s => s.id)).toEqual(["s1"])
  })

  it("lets a fresh key refresh restore a previously refused panel", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 2 })])
    await usePlansStore.getState().subscriptionChanged("s1", "env-a")
    expect(usePlansStore.getState().subscriptions[0].version).toBe(2)
    expect.soft(usePlansStore.getState().errors.subscriptions).toBeUndefined()
    expect.soft(usePlansStore.getState().failed).toBe(false)
  })

  it("keeps a newer successful subscriptions read against an older 403 after key issuance", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    const old = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(old.promise).mockResolvedValueOnce([sub({ version: 3 })])
    const refresh = usePlansStore.getState().subscriptionChanged("s1", "env-a")
    await usePlansStore.getState().load("a1")
    old.reject(new ApiError("forbidden", 403))
    await refresh
    expect(usePlansStore.getState().subscriptions[0].version).toBe(3)
    expect(usePlansStore.getState().errors.subscriptions).toBeUndefined()
  })
})

describe("review 54cb4af: one panel, one full read, one partial read and one 403", () => {
  for (const panel of ["subscriptions", "plans"] as const) {
    for (const first of ["full", "partial"] as const) {
      for (const denied of ["full", "partial"] as const) {
        for (const early of ["full", "partial"] as const) {
          it(`${panel}: start ${first} first, deny ${denied}, finish ${early} first`, async () => {
            serve({ subs: [sub()] })
            const state = usePlansStore.getState
            await state().load("a1")
            const responses = { full: Promise.withResolvers<void>(), partial: Promise.withResolvers<void>() }
            const begin = (kind: "full" | "partial") => {
              const ready = responses[kind].promise
              if (panel === "plans") vi.mocked(api.listPlans).mockReturnValueOnce(ready.then(() => [plan({ version: 2 })]))
              else vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(ready.then(() => [sub({ version: 2 })]))
              if (kind === "full") return state().load("a1")
              return panel === "plans" ? state().reloadPlans() : state().subscriptionChanged("s1", "env-a")
            }
            const other = (kind: "full" | "partial") => kind === "full" ? "partial" : "full"
            const requests = { [first]: begin(first), [other(first)]: begin(other(first)) }
            for (const kind of [early, other(early)] as const) {
              if (kind === denied) responses[kind].reject(new ApiError("forbidden", 403))
              else responses[kind].resolve()
              try {
                await requests[kind]
              } catch (err) {
                if (kind !== denied || !(err instanceof ApiError) || err.status !== 403) throw err
              }
            }

            // Both requests were pending. Only an already committed success
            // of the later request can supersede the earlier refusal.
            const superseded = denied === first && denied !== early
            expect(state().errors[panel]).toBe(superseded ? undefined : "forbidden")
            expect(state()[panel].map(x => x.version)).toEqual(superseded ? [2] : [])
            expect(state().applications.map(x => x.id)).toEqual(["app1"])
            expect(state().failed).toBe(!superseded)
          })
        }
      }
    }
  }
})

describe("plans console: a refusal on a partial read is the panel's, an outage is not", () => {
  it("clears the stale warning when a reload of the plans is refused", async () => {
    serve()
    await usePlansStore.getState().load("a1")
    vi.mocked(api.listPlans).mockRejectedValueOnce(new ApiError("unavailable", 503))
    await usePlansStore.getState().reloadPlans()
    expect(usePlansStore.getState().plansStale).toBe(true)
    vi.mocked(api.listPlans).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await usePlansStore.getState().reloadPlans()
    const state = usePlansStore.getState()
    expect(state.errors.plans).toBe("forbidden")
    expect(state.plans).toEqual([])
    expect(state.plansStale).toBe(false)
  })

  it("answers a refused key refresh in the panel, and an outage to the caller", async () => {
    serve({ subs: [sub()] })
    await usePlansStore.getState().load("a1")
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await expect(usePlansStore.getState().subscriptionChanged("s1", "env-a")).resolves.toBeUndefined()
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 2 })])
    await usePlansStore.getState().subscriptionChanged("s1", "env-a")
    expect(usePlansStore.getState().subscriptions[0].version).toBe(2)
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("unavailable", 503))
    await expect(usePlansStore.getState().subscriptionChanged("s1", "env-a")).rejects.toThrow()
    expect(usePlansStore.getState().errors.subscriptions).toBeUndefined()
    expect(usePlansStore.getState().subscriptions[0].version).toBe(2)
  })
})

describe("review 8a3ecdc: the open key manager belongs to the current readable subscription", () => {
  const openManager = async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.listPlanKeys).mockResolvedValueOnce([key({ hint: "old1" })])
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "keys.manage" }))
    expect(await screen.findByText("…old1")).toBeTruthy()
  }

  it("dismisses management after revoke succeeds and the subscription refresh is forbidden", async () => {
    await openManager()
    vi.mocked(api.revokePlanKey).mockResolvedValueOnce(key({ hint: "old1", revoked_at: "2026-12-02T00:00:00Z" }))
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await click(screen.getByRole("button", { name: "keys.revoke" }))
    expect(api.revokePlanKey).toHaveBeenCalledWith("k1")
    expect(shown.success).toHaveBeenCalledWith("keys.revoked")
    expect(usePlansStore.getState().errors.subscriptions).toBe("forbidden")
    expect(usePlansStore.getState().subscriptions).toEqual([])
    expect.soft(screen.queryByText("…old1")).toBeNull()
    expect.soft(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
    expect.soft(screen.queryByText("keys.manageTitle")).toBeNull()
    expect(screen.getByText("subscriptions.forbidden")).toBeTruthy()
    // A new read may recover the panel, never reopen an old dialog.
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 2 })])
    await act(async () => { await usePlansStore.getState().load("a1") })
    expect.soft(screen.queryByText("keys.manageTitle")).toBeNull()
    expect.soft(screen.queryByRole("button", { name: "keys.manage" })).toBeTruthy()
  })

  it("does not retain old key rows or actions on reopening the same subscription and receiving 403", async () => {
    await openManager()
    await click(screen.getByRole("button", { name: "keys.done" }))
    vi.mocked(api.listPlanKeys).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await click(screen.getByRole("button", { name: "keys.manage" }))
    expect(api.listPlanKeys).toHaveBeenCalledTimes(2)
    expect.soft(screen.queryByText("…old1")).toBeNull()
    expect.soft(screen.queryByRole("button", { name: "keys.revoke" })).toBeNull()
    expect.soft(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
    expect(api.issuePlanKey).not.toHaveBeenCalled()
    expect(api.revokePlanKey).not.toHaveBeenCalled()
  })

  it("does not allow a cached key row to be revoked while the next list is pending", async () => {
    await openManager()
    await click(screen.getByRole("button", { name: "keys.done" }))
    const next = Promise.withResolvers<PlanKey[]>()
    vi.mocked(api.listPlanKeys).mockReturnValueOnce(next.promise)
    await click(screen.getByRole("button", { name: "keys.manage" }))
    expect.soft(screen.queryByText("…old1")).toBeNull()
    expect.soft(screen.queryByRole("button", { name: "keys.revoke" })).toBeNull()
    await act(async () => { next.resolve([key({ id: "k2", hint: "new2" })]) })
    expect(screen.getByText("…new2")).toBeTruthy()
    expect(screen.getByRole("button", { name: "keys.revoke" })).toBeTruthy()
  })

  it("stops offering rotation if a successful refresh now says the subscription is closed", async () => {
    await openManager()
    vi.mocked(api.revokePlanKey).mockResolvedValueOnce(key({ hint: "old1", revoked_at: "2026-12-02T00:00:00Z" }))
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ status: "closed", version: 3 })])
    await click(screen.getByRole("button", { name: "keys.revoke" }))
    expect(usePlansStore.getState().subscriptions[0].status).toBe("closed")
    expect(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
  })

  it("delivers a rotated key once even when the next subscription list is forbidden", async () => {
    await openManager()
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key({ id: "k2" }), token: TOKEN })
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await click(screen.getByRole("button", { name: "keys.rotate" }))
    expect(api.issuePlanKey).toHaveBeenCalledWith("s1", 1, { rotate: true })
    expect(issuedPlanKey()?.token === TOKEN).toBe(true)
    await click(await screen.findByRole("button", { name: "keys.done" }))
    expect(issuedPlanKey()).toBeNull()
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
    expect(screen.getByText("subscriptions.forbidden")).toBeTruthy()
    expect(api.issuePlanKey).toHaveBeenCalledOnce()
  })

  it("keeps working with an accepted subscription after a successful revocation", async () => {
    await openManager()
    vi.mocked(api.revokePlanKey).mockResolvedValueOnce(key({ hint: "old1", revoked_at: "2026-12-02T00:00:00Z" }))
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 2 })])
    await click(screen.getByRole("button", { name: "keys.revoke" }))
    expect(screen.getByText("keys.revokedState")).toBeTruthy()
    expect(screen.queryByRole("button", { name: "keys.revoke" })).toBeNull()
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key({ id: "k2" }), token: TOKEN })
    await click(screen.getByRole("button", { name: "keys.rotate" }))
    expect(api.issuePlanKey).toHaveBeenCalledWith("s1", 2, { rotate: true })
    expect(issuedPlanKey()?.token === TOKEN).toBe(true)
    await click(screen.getByRole("button", { name: "keys.done" }))
  })
})

describe("review 8a3ecdc: independent refusals, stale revision and recovery", () => {
  it("recovers from two partial denials one panel at a time", async () => {
    serve({ subs: [sub()] })
    const state = usePlansStore.getState
    await state().load("a1")
    vi.mocked(api.listPlans).mockRejectedValueOnce(new ApiError("forbidden", 403))
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await Promise.all([state().reloadPlans(), state().subscriptionChanged("s1", "env-a")])
    expect(state().errors).toEqual({ plans: "forbidden", subscriptions: "forbidden" })
    expect(state().plans).toEqual([])
    expect(state().subscriptions).toEqual([])
    await state().subscriptionChanged("s1", "env-a")
    expect(state().errors).toEqual({ plans: "forbidden" })
    expect(state().failed).toBe(true)
    expect(state().plans).toEqual([])
    expect(state().subscriptions.map(s => s.id)).toEqual(["s1"])
    await state().reloadPlans()
    expect(state().failed).toBe(false)
    expect(state().errors).toEqual({})
    expect(state().plans.map(p => p.id)).toEqual(["p1"])
  })

  it("keeps the most recent stale warning across two outages and a delayed intermediate success", async () => {
    serve()
    const state = usePlansStore.getState
    await state().load("a1")
    const old = Promise.withResolvers<Plan[]>()
    const middle = Promise.withResolvers<Plan[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(old.promise).mockReturnValueOnce(middle.promise)
      .mockRejectedValueOnce(new ApiError("unavailable", 503))
    const one = state().reloadPlans()
    const two = state().reloadPlans()
    await state().reloadPlans()
    expect(state().plansStale).toBe(true)
    old.reject(new ApiError("unavailable", 503))
    await one
    middle.resolve([plan({ version: 2 })])
    await two
    expect(state().plansStale).toBe(true)
    vi.mocked(api.listPlans).mockResolvedValueOnce([plan({ version: 3 })])
    await state().load("a1")
    expect(state().plansStale).toBe(false)
    expect(state().plans[0].version).toBe(3)
  })

  it("drops both partial replies across a session boundary", async () => {
    serve({ subs: [sub()] })
    const state = usePlansStore.getState
    await state().load("a1")
    const plans = Promise.withResolvers<Plan[]>()
    const subs = Promise.withResolvers<PlanSubscription[]>()
    vi.mocked(api.listPlans).mockReturnValueOnce(plans.promise)
    vi.mocked(api.listPlanSubscriptions).mockReturnValueOnce(subs.promise)
    const pending = Promise.all([state().reloadPlans(), state().subscriptionChanged("s1", "env-a")])
    const session = state().session
    window.dispatchEvent(new StorageEvent("storage", { key: "session_id", oldValue: "A", newValue: "B" }))
    expect(state().session).toBeGreaterThan(session)
    serve({ plans: [plan({ id: "p2" })], subs: [sub({ id: "s2", plan_id: "p2" })] })
    await state().load("a1")
    plans.reject(new ApiError("unavailable", 503))
    subs.reject(new ApiError("forbidden", 403))
    await pending
    expect(state().plansStale).toBe(false)
    expect(state().errors).toEqual({})
    expect(state().plans.map(p => p.id)).toEqual(["p2"])
    expect(state().subscriptions.map(s => s.id)).toEqual(["s2"])
  })
})

describe("plans console: key management reads its subscription from the panel", () => {
  const open = async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.listPlanKeys).mockResolvedValueOnce([key({ hint: "old1" })])
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "keys.manage" }))
    expect(await screen.findByText("…old1")).toBeTruthy()
  }

  it("says in the dialog that its keys were refused, and offers no action on them", async () => {
    serve({ subs: [sub()] })
    vi.mocked(api.listPlanKeys).mockRejectedValueOnce(new ApiError("forbidden", 403))
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "keys.manage" }))
    expect(await screen.findByText("keys.forbidden")).toBeTruthy()
    expect(screen.queryByText("loading")).toBeNull()
    expect(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
    expect(screen.getByRole("button", { name: "keys.done" })).toBeTruthy()
  })

  it("ends management when a newer read no longer lists its subscription", async () => {
    await open()
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([])
    await act(async () => { await usePlansStore.getState().load("a1") })
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 2 })])
    await act(async () => { await usePlansStore.getState().load("a1") })
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
  })

  it("rotates at the version the panel holds now", async () => {
    await open()
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 4 })])
    await act(async () => { await usePlansStore.getState().load("a1") })
    vi.mocked(api.issuePlanKey).mockResolvedValueOnce({ key: key({ id: "k2" }), token: TOKEN })
    await click(screen.getByRole("button", { name: "keys.rotate" }))
    expect(api.issuePlanKey).toHaveBeenCalledWith("s1", 4, { rotate: true })
    await click(await screen.findByRole("button", { name: "keys.done" }))
  })
})

describe("review 91d2e84: each key list belongs to one opening", () => {
  const manage = async () => click(await screen.findByRole("button", { name: "keys.manage" }))
  const done = async () => click(screen.getByRole("button", { name: "keys.done" }))
  const refresh = async () => act(async () => { await usePlansStore.getState().load("a1") })
  const noKeyActions = () => {
    expect(screen.queryByRole("button", { name: "keys.revoke" })).toBeNull()
    expect(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
  }
  const startPending = async () => {
    serve({ subs: [sub()] })
    const first = Promise.withResolvers<PlanKey[]>()
    vi.mocked(api.listPlanKeys).mockReturnValueOnce(first.promise)
    render(<ApiPlansPage />)
    await manage()
    expect(screen.getByText("keys.manageTitle")).toBeTruthy()
    noKeyActions()
    return first
  }

  for (const [status, message] of [[403, "keys.forbidden"], [503, "keys.failed"]] as const) {
    it(`recovers from a ${status} on keys by reopening without reloading subscriptions`, async () => {
      serve({ subs: [sub()] })
      vi.mocked(api.listPlanKeys).mockRejectedValueOnce(new ApiError("request failed", status))
        .mockResolvedValueOnce([key({ hint: "new2" })])
      render(<ApiPlansPage />)
      await manage()
      expect(await screen.findByText(message)).toBeTruthy()
      noKeyActions()
      expect(usePlansStore.getState().errors.subscriptions).toBeUndefined()
      expect(usePlansStore.getState().subscriptions).toEqual([sub()])
      await done()
      await manage()
      expect(await screen.findByText("…new2")).toBeTruthy()
      expect(screen.queryByText(message)).toBeNull()
      expect(screen.getByRole("button", { name: "keys.rotate" })).toBeTruthy()
      expect(screen.getByRole("button", { name: "keys.revoke" })).toBeTruthy()
      expect(api.listPlanKeys).toHaveBeenCalledTimes(2)
      expect(api.listPlanSubscriptions).toHaveBeenCalledTimes(1)
    })
  }

  it("keeps a denial after the previous opening succeeds late for the same ID", async () => {
    const first = await startPending()
    await done()
    vi.mocked(api.listPlanKeys).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await manage()
    expect(await screen.findByText("keys.forbidden")).toBeTruthy()
    await act(async () => { first.resolve([key({ hint: "old1" })]) })
    expect(screen.queryByText("…old1")).toBeNull()
    expect(screen.getByText("keys.forbidden")).toBeTruthy()
    noKeyActions()
  })

  it("keeps the new key list after the previous opening is denied late", async () => {
    const first = await startPending()
    await done()
    vi.mocked(api.listPlanKeys).mockResolvedValueOnce([key({ hint: "new2" })])
    await manage()
    expect(await screen.findByText("…new2")).toBeTruthy()
    await act(async () => { first.reject(new ApiError("forbidden", 403)) })
    expect(screen.queryByText("keys.forbidden")).toBeNull()
    expect(screen.getByText("…new2")).toBeTruthy()
    expect(screen.getByRole("button", { name: "keys.rotate" })).toBeTruthy()
  })

  it("drops pending keys when subscriptions are denied, even if the panel recovers first", async () => {
    const first = await startPending()
    vi.mocked(api.listPlanSubscriptions).mockRejectedValueOnce(new ApiError("forbidden", 403))
    await refresh()
    expect(screen.getByText("subscriptions.forbidden")).toBeTruthy()
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
    await refresh()
    expect(screen.getByRole("button", { name: "keys.manage" })).toBeTruthy()
    await act(async () => { first.resolve([key({ hint: "old1" })]) })
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
    expect(screen.queryByText("…old1")).toBeNull()
    expect(api.listPlanKeys).toHaveBeenCalledTimes(1)
  })

  it("drops a pending key list across sessions even when the new session manages the same ID", async () => {
    const first = await startPending()
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: "session_id", oldValue: "A", newValue: "B" }))
    })
    expect(screen.queryByText("keys.manageTitle")).toBeNull()
    vi.mocked(api.listPlanKeys).mockResolvedValueOnce([key({ hint: "new2" })])
    await manage()
    expect(await screen.findByText("…new2")).toBeTruthy()
    await act(async () => { first.resolve([key({ hint: "old1" })]) })
    expect(screen.queryByText("…old1")).toBeNull()
    expect(screen.getByText("…new2")).toBeTruthy()
    expect(api.listPlanKeys).toHaveBeenCalledTimes(2)
  })

  it("honors a pause while keys load and does not refetch keys on each panel refresh", async () => {
    const first = await startPending()
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ status: "paused", version: 2 })])
    await refresh()
    await act(async () => { first.resolve([key({ hint: "new2" })]) })
    expect(screen.getByText("…new2")).toBeTruthy()
    expect(screen.queryByRole("button", { name: "keys.rotate" })).toBeNull()
    vi.mocked(api.listPlanSubscriptions).mockResolvedValueOnce([sub({ version: 3 })])
    await refresh()
    expect(screen.getByRole("button", { name: "keys.rotate" })).toBeTruthy()
    expect(api.listPlanKeys).toHaveBeenCalledTimes(1)
    expect(api.issuePlanKey).not.toHaveBeenCalled()
  })

  it("distinguishes both key read failures in each language", () => {
    for (const messages of [en, ptBR]) {
      const { forbidden, failed } = messages.apiPlans.keys
      expect(forbidden.trim()).not.toBe("")
      expect(failed.trim()).not.toBe("")
      expect(forbidden).not.toBe(failed)
    }
  })
})
