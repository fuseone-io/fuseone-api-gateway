// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api, ApiError } from "@/lib/api-client"
import { activeEnvironmentId, isEnvironmentChange, onEnvironmentChange } from "@/lib/active-environment"
import type {
  AdhereRequest,
  ApiAdhesion,
  Plan,
  PlanApplication,
  PlanSubscription,
  SubscriptionAction,
} from "@/types/plans"

// An API's plans, its subscriptions and adhesion in the active
// environment, and the applications of the plans model. An issued key is
// never kept here: see lib/issued-plan-keys.
//
// What is kept belongs to one scope: an API in one environment. Moving to
// another API or environment clears it at once, and any answer started in
// the scope left (reads and writes alike) is dropped, even after A → B → A.
// Each panel is read on its own: a role that cannot read one still sees
// the others.
export type PlansPanel = "plans" | "subscriptions" | "adhesion" | "applications"
export type PanelFailure = "forbidden" | "failed"

interface PlansState {
  apiId: string | null
  environmentId: string | null
  plans: Plan[]
  subscriptions: PlanSubscription[]
  adhesion: ApiAdhesion | null
  applications: PlanApplication[]
  loading: boolean
  /** Whether the scope was read once: until then the page shows a placeholder. */
  ready: boolean
  /** Some panel could not be read. */
  failed: boolean
  errors: Partial<Record<PlansPanel, PanelFailure>>
  /** The plans shown may no longer be what the environment serves: a read after a change failed. */
  plansStale: boolean

  reset: () => void
  load: (apiId: string) => Promise<void>
  loadApplications: () => Promise<void>

  createPlan: (body: { slug: string; name: string; security: string; validation: string }) => Promise<Plan>
  /** version: the plan's version the operator confirmed; by default, the one shown now. */
  planAction: (planId: string, action: "publish" | "deprecate" | "close", version?: number) => Promise<Plan>
  /** Reads the plans again, as the environment serves them now. */
  reloadPlans: () => Promise<void>
  saveOffer: (planId: string, offer: { name: string; description: string; characteristics: string[] }) => Promise<Plan>

  requestSubscription: (planId: string, applicationId: string) => Promise<PlanSubscription>
  decide: (subscriptionId: string, action: SubscriptionAction) => Promise<PlanSubscription>
  /** Reads the subscriptions again, if the tab is still in the environment given (by default, the active one). */
  subscriptionChanged: (subscriptionId: string, environmentId?: string | null) => Promise<void>

  adhere: (body: AdhereRequest) => Promise<ApiAdhesion>

  createApplication: (body: { slug: string; name: string; description: string }) => Promise<PlanApplication>
  archiveApplication: (id: string) => Promise<PlanApplication>
}

const empty = {
  plans: [],
  subscriptions: [],
  adhesion: null,
  applications: [],
  loading: false,
  ready: false,
  failed: false,
  errors: {},
  plansStale: false,
}

const initial = { apiId: null, environmentId: null, ...empty }

// scope changes at every reset, API change and environment switch: an
// answer started in an earlier scope is not used. reads orders the loads
// of one scope: only the latest commits.
let scope = 0
let reads = 0

const failure = (err: unknown): PanelFailure =>
  err instanceof ApiError && err.status === 403 ? "forbidden" : "failed"

const replace = <T extends { id: string }>(list: T[], item: T) =>
  list.some((x) => x.id === item.id) ? list.map((x) => (x.id === item.id ? item : x)) : [...list, item]

export const usePlansStore = create<PlansState>()((set, get) => {
  // Runs fn's answer through commit only if the scope it started in is current.
  const inScope = async <T>(fn: () => Promise<T>, commit: (v: T) => void): Promise<T> => {
    const mine = scope
    const v = await fn()
    if (mine === scope) commit(v)
    return v
  }

  return {
    ...initial,

    reset: () => {
      scope++
      reads++
      set({ ...initial })
    },

    load: async (apiId) => {
      const environmentId = activeEnvironmentId()
      const cur = get()
      if (cur.apiId !== apiId || cur.environmentId !== environmentId) {
        scope++
        set({ ...empty, apiId, environmentId })
      }
      const mine = ++reads
      const myScope = scope
      set({ loading: true })
      const current = () => mine === reads && myScope === scope
      const panels: [PlansPanel, () => Promise<unknown>][] = [
        ["plans", () => api.listPlans(apiId)],
        ["subscriptions", () => api.listPlanSubscriptions({ api_id: apiId })],
        ["adhesion", () => api.getApiAdhesion(apiId)],
        ["applications", () => api.listPlanApplications()],
      ]
      const results = await Promise.allSettled(panels.map(([, read]) => read()))
      if (!current()) return
      const next: Partial<PlansState> = {}
      const errors: Partial<Record<PlansPanel, PanelFailure>> = {}
      results.forEach((r, i) => {
        const panel = panels[i][0]
        if (r.status === "fulfilled") Object.assign(next, { [panel]: r.value })
        else if (!isEnvironmentChange(r.reason)) errors[panel] = failure(r.reason)
      })
      // A panel that failed shows nothing of an earlier read.
      for (const panel of Object.keys(errors) as PlansPanel[]) {
        Object.assign(next, { [panel]: panel === "adhesion" ? null : [] })
      }
      set({ ...next, errors, failed: Object.keys(errors).length > 0, loading: false, ready: true,
        plansStale: false })
    },

    loadApplications: async () => {
      const mine = ++reads
      const myScope = scope
      set({ loading: true })
      try {
        const applications = await api.listPlanApplications()
        if (mine !== reads || myScope !== scope) return
        set((s) => {
          const errors = { ...s.errors }
          delete errors.applications
          return { applications, errors, failed: Object.keys(errors).length > 0, loading: false, ready: true }
        })
      } catch (err) {
        if (mine !== reads || myScope !== scope || isEnvironmentChange(err)) return
        set((s) => ({ applications: [], errors: { ...s.errors, applications: failure(err) }, failed: true,
          loading: false, ready: true }))
      }
    },

    createPlan: async (body) => {
      const apiId = get().apiId as string
      return inScope(() => api.createPlan(apiId, body), (plan) => set((s) => ({ plans: replace(s.plans, plan) })))
    },

    planAction: async (planId, action, version) => {
      const { apiId, plans } = get()
      const cur = plans.find((p) => p.id === planId)
      if (!apiId || !cur) throw new Error("plan not found")
      const call = { publish: api.publishPlan, deprecate: api.deprecatePlan, close: api.closePlan }[action]
      const mine = scope
      const plan = await call(apiId, planId, version ?? cur.version)
      if (mine !== scope) return plan
      set((s) => ({ plans: replace(s.plans, plan) }))
      if (action === "close") {
        // Closing ends its subscriptions and keys.
        await inScope(() => api.listPlanSubscriptions({ api_id: apiId }), (subscriptions) => set({ subscriptions }))
      }
      return plan
    },

    reloadPlans: async () => {
      const apiId = get().apiId
      if (!apiId) return
      const mine = scope
      try {
        const plans = await api.listPlans(apiId)
        if (mine !== scope) return
        set((s) => {
          const errors = { ...s.errors }
          delete errors.plans
          return { plans, errors, failed: Object.keys(errors).length > 0, plansStale: false }
        })
      } catch (err) {
        if (mine !== scope || isEnvironmentChange(err)) return
        set({ plansStale: true })
      }
    },

    saveOffer: async (planId, offer) => {
      const { apiId, plans } = get()
      const cur = plans.find((p) => p.id === planId)
      if (!apiId || !cur) throw new Error("plan not found")
      return inScope(() => api.patchPlan(apiId, planId, cur.version, offer),
        (plan) => set((s) => ({ plans: replace(s.plans, plan) })))
    },

    requestSubscription: async (planId, applicationId) =>
      inScope(() => api.requestPlanSubscription({ plan_id: planId, application_id: applicationId }),
        (sub) => set((s) => ({ subscriptions: replace(s.subscriptions, sub) }))),

    decide: async (subscriptionId, action) => {
      const cur = get().subscriptions.find((x) => x.id === subscriptionId)
      if (!cur) throw new Error("subscription not found")
      return inScope(() => api.decidePlanSubscription(subscriptionId, action, cur.version),
        (sub) => set((s) => ({ subscriptions: replace(s.subscriptions, sub) })))
    },

    // A key issued or revoked changes its subscription's version.
    subscriptionChanged: async (subscriptionId, environmentId) => {
      const { apiId, environmentId: here } = get()
      if (!apiId) return
      if (environmentId !== undefined && environmentId !== here) return
      try {
        await inScope(() => api.listPlanSubscriptions({ api_id: apiId }), (subscriptions) => {
          if (subscriptions.some((x) => x.id === subscriptionId)) set({ subscriptions })
        })
      } catch (err) {
        if (!isEnvironmentChange(err)) throw err
      }
    },

    // A deployment under plans changes the revisions served: read them again.
    adhere: async (body) => {
      const apiId = get().apiId as string
      const mine = scope
      const adhesion = await api.adhereApi(apiId, body)
      if (mine !== scope) return adhesion
      set({ adhesion })
      await get().reloadPlans()
      return adhesion
    },

    createApplication: async (body) =>
      inScope(() => api.createPlanApplication(body), (app) => set((s) => ({ applications: replace(s.applications, app) }))),

    archiveApplication: async (id) => {
      const cur = get().applications.find((a) => a.id === id)
      if (!cur) throw new Error("application not found")
      return inScope(() => api.archivePlanApplication(id, cur.version),
        (app) => set((s) => ({ applications: replace(s.applications, app) })))
    },
  }
})

// A switch leaves the scope at once: nothing of the environment left stays
// on screen while the next one is read.
onEnvironmentChange(() => {
  const { apiId } = usePlansStore.getState()
  scope++
  reads++
  usePlansStore.setState({ ...empty, apiId, environmentId: activeEnvironmentId() })
})
