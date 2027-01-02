// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import ApiPlansPage from "@/app/(dashboard)/apis/[id]/plans/page"
import { EnvironmentScope } from "@/components/environment-scope"
import { useEnvironmentStore } from "@/stores/environment-store"
import { api, ApiError } from "@/lib/api-client"
import { usePlansStore } from "@/stores/plans-store"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { ApiAdhesion, Plan, PlanApplication, PlanSubscription } from "@/types/plans"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: {
      getApi: vi.fn(),
      listPlans: vi.fn(),
      createPlan: vi.fn(),
      patchPlan: vi.fn(),
      publishPlan: vi.fn(),
      deprecatePlan: vi.fn(),
      closePlan: vi.fn(),
      listPlanSubscriptions: vi.fn(),
      requestPlanSubscription: vi.fn(),
      decidePlanSubscription: vi.fn(),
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

const TOKEN = "fo_pk_" + "k".repeat(43)

const plan = (over: Partial<Plan> = {}): Plan => ({
  id: "p1", api_definition_id: "a1", slug: "gold", security: "api_key", status: "staging", validation: "manual",
  name: "Gold", description: "For partners", characteristics: ["100 rps"], position: 0, latest_revision: null,
  version: 1, ...over,
})
const app: PlanApplication = { id: "app1", slug: "shop", name: "Shop", description: "", status: "active",
  owner_id: "u1", version: 1 }
const sub = (over: Partial<PlanSubscription> = {}): PlanSubscription => ({
  id: "s1", api_definition_id: "a1", plan_id: "p1", application_id: "app1", environment_id: "env-a",
  status: "pending", version: 1, ...over,
})
const adhesion = (over: Partial<ApiAdhesion> = {}, env: Partial<ApiAdhesion["environment"]> = {}): ApiAdhesion => ({
  state: "none", target_revision: 0, waiting: [],
  environment: { adhered_apis: 0, offline_window_accepted: false, offline_window_seconds: null, not_ready: [], ...env },
  ...over,
})

function serve(o: { plans?: Plan[]; subs?: PlanSubscription[]; adhesion?: ApiAdhesion } = {}) {
  vi.mocked(api.getApi).mockResolvedValue({ id: "a1", name: "Orders" } as never)
  vi.mocked(api.listPlans).mockResolvedValue(o.plans ?? [plan()])
  vi.mocked(api.listPlanSubscriptions).mockResolvedValue(o.subs ?? [])
  vi.mocked(api.getApiAdhesion).mockResolvedValue(o.adhesion ?? adhesion())
  vi.mocked(api.listPlanApplications).mockResolvedValue([app])
  vi.mocked(api.listPlanKeys).mockResolvedValue([])
}

beforeEach(() => {
  usePlansStore.getState().reset()
})
afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const click = async (el: HTMLElement) => {
  await act(async () => { fireEvent.click(el) })
}

describe("console: an API's plans", () => {
  it("has the security and the portal offer tabs", async () => {
    serve()
    render(<ApiPlansPage />)
    expect(await screen.findByRole("tab", { name: "tabs.security" })).toBeTruthy()
    expect(screen.getByRole("tab", { name: "tabs.offer" })).toBeTruthy()
  })

  it("offers the actions each status allows, with the plan's version", async () => {
    serve({ plans: [plan(), plan({ id: "p2", slug: "silver", name: "Silver", status: "published", latest_revision: 1, version: 5 })] })
    vi.mocked(api.publishPlan).mockResolvedValue(plan({ status: "published", version: 2 }))
    render(<ApiPlansPage />)
    const gold = (await screen.findByText("gold")).closest("tr") as HTMLElement
    const silver = screen.getByText("silver").closest("tr") as HTMLElement
    expect(within(silver).queryByRole("button", { name: "actions.publish" })).toBeNull()
    expect(within(silver).getByRole("button", { name: "actions.deprecate" })).toBeTruthy()
    expect(within(silver).getByRole("button", { name: "actions.close" })).toBeTruthy()
    await click(within(gold).getByRole("button", { name: "actions.publish" }))
    expect(api.publishPlan).toHaveBeenCalledWith("a1", "p1", 1)
  })

  it("activates plans in an environment only once the operator states the nodes out of view were retired", async () => {
    serve()
    vi.mocked(api.adhereApi).mockResolvedValue(adhesion({ state: "transition", activated: true }, { adhered_apis: 1 }))
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "adhesion.activate" }))
    const dialog = await screen.findByRole("dialog")
    const confirm = within(dialog).getByRole("button", { name: "adhesion.confirm" })
    expect(confirm.hasAttribute("disabled")).toBe(true)
    await click(within(dialog).getByRole("checkbox", { name: "adhesion.retired" }))
    expect(confirm.hasAttribute("disabled")).toBe(false)
    await click(confirm)
    expect(api.adhereApi).toHaveBeenCalledWith("a1", { unlisted_nodes_retired: true, offline_window_seconds: 900 })
  })

  it("lists the gateways that hold an activation, and does not send it", async () => {
    serve({ adhesion: adhesion({}, { not_ready: [{ data_plane: "old-gw", reason: "legacy_gateway" }] }) })
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "adhesion.activate" }))
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText(/old-gw/)).toBeTruthy()
    await click(within(dialog).getByRole("checkbox", { name: "adhesion.retired" }))
    expect(within(dialog).getByRole("button", { name: "adhesion.confirm" }).hasAttribute("disabled")).toBe(true)
  })

  it("shows what keeps the API from its protection, and does not send the adhesion", async () => {
    serve({ adhesion: adhesion({ blockers: [{ code: "overlapping_route", resource: "routes/catch-all" }] },
      { adhered_apis: 2, offline_window_accepted: true, offline_window_seconds: 900 }) })
    render(<ApiPlansPage />)
    expect(await screen.findByText("adhesion.blocked")).toBeTruthy()
    expect(screen.getByText(/routes\/catch-all/).textContent).toContain("adhesion.blockers.overlapping_route")
    await click(screen.getByRole("button", { name: "adhesion.adhere" }))
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByRole("button", { name: "adhesion.confirm" }).hasAttribute("disabled")).toBe(true)
    expect(api.adhereApi).not.toHaveBeenCalled()
  })

  it("names every reason a gateway is waited for in both languages", () => {
    const reasons = ["no_serving_node", "legacy_gateway", "offline_start_allowed", "cache_unsafe", "behind_target",
      "no_lease", "undeclared_control_plane"]
    for (const messages of [en, ptBR]) {
      const a = ((messages as Record<string, unknown>).apiPlans as Record<string, Record<string, unknown>>).adhesion
      for (const r of reasons) {
        expect(typeof (a.reasons as Record<string, string>)?.[r], r).toBe("string")
      }
    }
  })

  it("names every blocker in both languages", () => {
    const codes = ["overlapping_route", "unbound_route", "route_match", "competing_authentication", "identity_write",
      "shared_cache", "local_reply", "offline_window", "legacy_portal_plans", "legacy_subscriptions",
      "bound_consumers", "keyless_plans"]
    for (const messages of [en, ptBR]) {
      const a = ((messages as Record<string, unknown>).apiPlans as Record<string, Record<string, unknown>>).adhesion
      expect(typeof a.blocked).toBe("string")
      for (const code of codes) {
        expect(typeof (a.blockers as Record<string, string>)?.[code], code).toBe("string")
      }
    }
  })

  it("adheres a later API without the activation's statement", async () => {
    serve({ adhesion: adhesion({}, { adhered_apis: 2, offline_window_accepted: true, offline_window_seconds: 900 }) })
    vi.mocked(api.adhereApi).mockResolvedValue(adhesion({ state: "transition", activated: false }, { adhered_apis: 3 }))
    render(<ApiPlansPage />)
    await click(await screen.findByRole("button", { name: "adhesion.adhere" }))
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).queryByRole("checkbox", { name: "adhesion.retired" })).toBeNull()
    await click(within(dialog).getByRole("button", { name: "adhesion.confirm" }))
    expect(api.adhereApi).toHaveBeenCalledWith("a1", {})
  })

  it("decides a subscription with its version", async () => {
    serve({ plans: [plan({ status: "published", latest_revision: 1 })], subs: [sub()] })
    vi.mocked(api.decidePlanSubscription).mockResolvedValue(sub({ status: "accepted", version: 2 }))
    render(<ApiPlansPage />)
    const row = (await screen.findByText("Shop")).closest("tr") as HTMLElement
    await click(within(row).getByRole("button", { name: "subscriptions.approve" }))
    expect(api.decidePlanSubscription).toHaveBeenCalledWith("s1", "approve", 1)
  })

  it("shows an issued key once and keeps it nowhere", async () => {
    serve({ plans: [plan({ status: "published", latest_revision: 1 })], subs: [sub({ status: "accepted", version: 3 })] })
    vi.mocked(api.issuePlanKey).mockResolvedValue({
      key: { id: "k1", subscription_id: "s1", hint: "kkkk", created_at: "2027-01-01T00:00:00Z", expires_at: null,
        grace_until: null, replaced_by: null, revoked_at: null },
      token: TOKEN,
    })
    render(<ApiPlansPage />)
    const row = (await screen.findByText("Shop")).closest("tr") as HTMLElement
    await click(within(row).getByRole("button", { name: "keys.issue" }))
    expect(api.issuePlanKey).toHaveBeenCalledWith("s1", 3, { rotate: false })
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue(TOKEN)).toBeTruthy()
    expect(JSON.stringify(usePlansStore.getState())).not.toContain(TOKEN)
    await click(within(dialog).getByRole("button", { name: "keys.done" }))
    await waitFor(() => expect(screen.queryByDisplayValue(TOKEN)).toBeNull())
  })

  it("saves a plan's portal offer with its version", async () => {
    serve()
    vi.mocked(api.patchPlan).mockResolvedValue(plan({ name: "Gold+", version: 2 }))
    render(<ApiPlansPage />)
    const tab = await screen.findByRole("tab", { name: "tabs.offer" })
    await act(async () => { fireEvent.mouseDown(tab, { button: 0 }) })
    const name = await screen.findByLabelText("offer.name")
    await act(async () => { fireEvent.change(name, { target: { value: "Gold+" } }) })
    await click(screen.getByRole("button", { name: "offer.save" }))
    expect(api.patchPlan).toHaveBeenCalledWith("a1", "p1", 1, {
      name: "Gold+", description: "For partners", characteristics: ["100 rps"],
    })
  })

  it("warns when the environment's plans configuration nears its budget", async () => {
    serve({ adhesion: adhesion({}, { plans_snapshot: {
      budget_bytes: 33554432, stored_bytes: 26000000, message_bytes: 28000000, free_bytes: 5554432,
      utilization: 0.834, level: "warning", reason: "message", measured_at: "2027-01-02T00:00:00Z" } }) })
    render(<ApiPlansPage />)
    const warning = await screen.findByText(/^adhesion\.snapshot\.warning/)
    expect(warning.textContent).toContain('"percent":83')
    expect(warning.textContent).toContain('"free":"5.3 MiB"')
    expect(screen.getByText(/adhesion\.snapshot\.reasons\.message/)).toBeTruthy()
  })

  it("says nothing of the budget while the configuration is well within it", async () => {
    serve({ adhesion: adhesion({}, { plans_snapshot: {
      budget_bytes: 33554432, stored_bytes: 1000, message_bytes: 1200, free_bytes: 33553232,
      utilization: 0.00004, level: "ok", reason: "message", measured_at: null } }) })
    render(<ApiPlansPage />)
    await screen.findByText("adhesion.title")
    expect(screen.queryByText(/adhesion\.snapshot/)).toBeNull()
  })

  it("names a write refused past the plans budget", async () => {
    serve({ plans: [plan({ status: "published", latest_revision: 1 })], subs: [sub({ status: "accepted", version: 3 })] })
    const refused = new ApiError("the plans snapshot of the environment would exceed its budget", 409,
      "PLAN_SNAPSHOT_TOO_LARGE")
    vi.mocked(api.issuePlanKey).mockRejectedValue(refused)
    render(<ApiPlansPage />)
    const row = (await screen.findByText("Shop")).closest("tr") as HTMLElement
    await click(within(row).getByRole("button", { name: "keys.issue" }))
    expect(shown.error).toHaveBeenLastCalledWith("errors.snapshotTooLarge")
  })

  it("names a plan's publication refused past the plans budget", async () => {
    serve()
    vi.mocked(api.publishPlan).mockRejectedValue(new ApiError("x", 409, "PLAN_SNAPSHOT_TOO_LARGE"))
    render(<ApiPlansPage />)
    const gold = (await screen.findByText("gold")).closest("tr") as HTMLElement
    await click(within(gold).getByRole("button", { name: "actions.publish" }))
    expect(shown.error).toHaveBeenLastCalledWith("errors.snapshotTooLarge")
  })

  it("has the budget's texts in both languages", () => {
    for (const messages of [en, ptBR]) {
      const ns = (messages as Record<string, unknown>).apiPlans as Record<string, Record<string, unknown>>
      expect(typeof ns.errors?.snapshotTooLarge).toBe("string")
      const snap = ns.adhesion?.snapshot as Record<string, unknown>
      for (const k of ["warning", "full"]) expect(typeof snap?.[k], k).toBe("string")
      const reasons = snap?.reasons as Record<string, unknown>
      for (const k of ["message", "stored"]) expect(typeof reasons?.[k], k).toBe("string")
    }
  })

  it("has every text in both languages", () => {
    for (const messages of [en, ptBR]) {
      const ns = (messages as Record<string, unknown>).apiPlans as Record<string, Record<string, string>>
      expect(ns, "apiPlans").toBeTruthy()
      for (const key of ["tabs.security", "tabs.offer", "adhesion.activate", "adhesion.adhere", "adhesion.confirm",
        "adhesion.retired", "keys.issue", "keys.done", "offer.name", "offer.save", "actions.publish"]) {
        const [group, leaf] = key.split(".")
        expect(typeof ns[group]?.[leaf], key).toBe("string")
      }
    }
  })
})

describe("P1 review: plans in the dashboard environment scope", () => {
  beforeEach(() => {
    useEnvironmentStore.getState().setActiveEnvironment("env-a")
    serve({ plans: [plan({ status: "published", latest_revision: 1 })], subs: [sub({ status: "accepted" })] })
  })

  it("keeps a successful one-time issuance visible when the environment switches before the reply", async () => {
    const pending = Promise.withResolvers<Awaited<ReturnType<typeof api.issuePlanKey>>>()
    vi.mocked(api.issuePlanKey).mockReturnValueOnce(pending.promise)
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    await click(await screen.findByRole("button", { name: "keys.issue" }))
    expect(api.issuePlanKey).toHaveBeenCalledOnce()
    serve({ subs: [] })
    await act(async () => { useEnvironmentStore.getState().setActiveEnvironment("env-b") })
    await screen.findByText("subscriptions.empty")
    await act(async () => {
      pending.resolve({
        key: { id: "k1", subscription_id: "s1", hint: "kkkk", created_at: "2027-01-01T00:00:00Z",
          expires_at: null, grace_until: null, replaced_by: null, revoked_at: null },
        token: TOKEN,
      })
    })
    expect(screen.queryByDisplayValue(TOKEN)).not.toBeNull()
    expect(JSON.stringify(usePlansStore.getState())).not.toContain(TOKEN)
  })

  it("does not let the late adhesion of A change the status of B", async () => {
    await usePlansStore.getState().load("a1")
    const pending = Promise.withResolvers<ApiAdhesion>()
    vi.mocked(api.adhereApi).mockReturnValueOnce(pending.promise)
    const sending = usePlansStore.getState().adhere({ unlisted_nodes_retired: true, offline_window_seconds: 900 })
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    serve({ subs: [] })
    await usePlansStore.getState().load("a1")
    expect(usePlansStore.getState().adhesion?.state).toBe("none")
    pending.resolve(adhesion({ state: "active", activated: true }, { adhered_apis: 1 }))
    await sending.catch(() => undefined)
    expect(usePlansStore.getState().adhesion?.state).toBe("none")
  })

  it("discards the previous environment's subscriptions even if the next load fails", async () => {
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    await screen.findByText("Shop")
    vi.mocked(api.getApiAdhesion).mockRejectedValueOnce(new Error("unavailable"))
    vi.mocked(api.listPlanSubscriptions).mockResolvedValue([])
    await act(async () => { useEnvironmentStore.getState().setActiveEnvironment("env-b") })
    await screen.findByText("failed")
    expect(screen.queryByText("Shop") !== null).toBe(false)
  })

  it("renders the readable plans even when applications cannot be read", async () => {
    vi.mocked(api.listPlanApplications).mockRejectedValue(new Error("403"))
    render(<EnvironmentScope><ApiPlansPage /></EnvironmentScope>)
    await waitFor(() => expect(usePlansStore.getState().loading).toBe(false))
    expect(screen.queryByText("gold") !== null).toBe(true)
  })
})
