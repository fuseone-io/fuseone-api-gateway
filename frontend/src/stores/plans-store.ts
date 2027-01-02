// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api, ApiError } from "@/lib/api-client"
import { activeEnvironmentId, isEnvironmentChange, onEnvironmentChange } from "@/lib/active-environment"
import { onSessionEnd } from "@/lib/auth-session"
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
// the others. A read that overlaps a change (an adhesion, a close, a
// reply to a write) keeps the change: a panel changed since the read
// started takes the read item by item, each at its higher version, and
// keeps what the read did not return; a failed read leaves it as it is.
//
// All of it belongs to the sign-in session too: its end (see
// lib/auth-session) clears it and drops every answer still to come; when
// another session follows, session advances and the pages read again.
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
  /** Advances at each end of the sign-in session: the pages mount again. */
  session: number
  /** The session ended with none after it (a sign-out elsewhere): the pages read nothing. */
  ended: boolean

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

const initial = { apiId: null, environmentId: null, ...empty, session: 0, ended: false }

// scope changes at every reset, API change and environment switch: an
// answer started in an earlier scope is not used. reads orders the loads
// of one scope: only the latest commits.
let scope = 0
let reads = 0
// changes counts the commits of each panel, reads and writes: a read that
// commits over a panel changed since it started merges with it (settle).
const changes: Record<PlansPanel, number> = { plans: 0, subscriptions: 0, adhesion: 0, applications: 0 }
const changed = (...panels: PlansPanel[]) => { for (const p of panels) changes[p]++ }

// Each read of a panel, whole (load) or partial, starts at a tick of clock,
// and its answer is ordered by that start. A failure commits unless a read
// started after it committed first (latest); it empties the panel, and no
// read started before it committed (refused) commits after it: only a read
// started since clears it. A success commits unless such a refusal came.
let clock = 0
const latest: Record<PlansPanel, number> = { ...changes }
const refused: Record<PlansPanel, number> = { ...changes }
const start = () => ++clock
// A plans read that failed for an outage keeps the plans shown, marked
// stale (staleAt: its start), unless a plans write (wrote) or a read
// started after it committed first; only a read started after it clears
// the mark. A refusal is no outage: it empties the panel.
let wrote = 0
let staleAt = 0
const wrotePlans = () => {
  changed("plans")
  wrote = start()
}
const mayFail = (panel: PlansPanel, at: number) => latest[panel] < at
const maySucceed = (panel: PlansPanel, at: number) => refused[panel] < at
const succeeded = (panel: PlansPanel, at: number) => {
  changed(panel)
  latest[panel] = Math.max(latest[panel], at)
}
const failed = (panel: PlansPanel, at: number) => {
  succeeded(panel, at)
  refused[panel] = start()
}

type Versioned = { id: string; version: number }
// What a read of a list commits: as read, if the panel did not change
// since the read started (before); else the read item by item at the
// higher version of each, and what it did not return kept as it is.
const settle = <T extends Versioned>(panel: PlansPanel, before: number, current: T[], read: T[]): T[] => {
  if (changes[panel] === before) return read
  const kept = new Map(current.map((x) => [x.id, x]))
  const seen = new Set(read.map((x) => x.id))
  return [
    ...read.map((x) => { const c = kept.get(x.id); return c && c.version > x.version ? c : x }),
    ...current.filter((x) => !seen.has(x.id)),
  ]
}

const failure = (err: unknown): PanelFailure =>
  err instanceof ApiError && err.status === 403 ? "forbidden" : "failed"

// A write's reply takes its item's place unless a newer version of it was
// read meanwhile; a new item is added.
const replace = <T extends Versioned>(list: T[], item: T) =>
  list.some((x) => x.id === item.id)
    ? list.map((x) => (x.id === item.id && x.version <= item.version ? item : x))
    : [...list, item]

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
      set((s) => ({ ...initial, session: s.session }))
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
      const at = start()
      const before = { ...changes }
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
      const kept = get().errors
      const now = get()
      results.forEach((r, i) => {
        const panel = panels[i][0]
        // Older than what the panel shows: a failure after a newer read, a
        // success after a refusal, the adhesion read after an adhesion.
        const older = r.status === "rejected"
          ? !mayFail(panel, at)
          : !maySucceed(panel, at) || (panel === "adhesion" && changes.adhesion !== before.adhesion)
        if (older) {
          if (kept[panel]) errors[panel] = kept[panel]
          return
        }
        if (r.status === "fulfilled" && panel !== "adhesion") {
          const list = now[panel] as Versioned[]
          Object.assign(next, { [panel]: settle(panel, before[panel], list, r.value as Versioned[]) })
        } else if (r.status === "fulfilled") Object.assign(next, { [panel]: r.value })
        else if (!isEnvironmentChange(r.reason)) {
          errors[panel] = failure(r.reason)
          // A panel that failed shows nothing of an earlier read.
          Object.assign(next, { [panel]: panel === "adhesion" ? null : [] })
        }
      })
      // Plans read here clear the stale mark if it came from an older read;
      // plans refused here have nothing to mark.
      const plansStale = "plans" in next ? !errors.plans && now.plansStale && at < staleAt : now.plansStale
      for (const [panel] of panels) {
        if (!(panel in next)) continue
        if (errors[panel]) failed(panel, at)
        else succeeded(panel, at)
      }
      set({ ...next, errors, failed: Object.keys(errors).length > 0, loading: false, ready: true, plansStale })
    },

    loadApplications: async () => {
      const mine = ++reads
      const myScope = scope
      const at = start()
      const before = changes.applications
      set({ loading: true })
      try {
        const read = await api.listPlanApplications()
        if (mine !== reads || myScope !== scope) return
        if (!maySucceed("applications", at)) {
          set({ loading: false, ready: true })
          return
        }
        set((s) => {
          const applications = settle("applications", before, s.applications, read)
          const errors = { ...s.errors }
          delete errors.applications
          return { applications, errors, failed: Object.keys(errors).length > 0, loading: false, ready: true }
        })
        succeeded("applications", at)
      } catch (err) {
        if (mine !== reads || myScope !== scope || isEnvironmentChange(err)) return
        if (!mayFail("applications", at)) {
          set({ loading: false, ready: true })
          return
        }
        failed("applications", at)
        set((s) => ({ applications: [], errors: { ...s.errors, applications: failure(err) }, failed: true,
          loading: false, ready: true }))
      }
    },

    createPlan: async (body) => {
      const apiId = get().apiId as string
      return inScope(() => api.createPlan(apiId, body), (plan) => {
        wrotePlans()
        set((s) => ({ plans: replace(s.plans, plan) }))
      })
    },

    planAction: async (planId, action, version) => {
      const { apiId, plans } = get()
      const cur = plans.find((p) => p.id === planId)
      if (!apiId || !cur) throw new Error("plan not found")
      const call = { publish: api.publishPlan, deprecate: api.deprecatePlan, close: api.closePlan }[action]
      const mine = scope
      const plan = await call(apiId, planId, version ?? cur.version)
      if (mine !== scope) return plan
      wrotePlans()
      set((s) => ({ plans: replace(s.plans, plan) }))
      if (action === "close") {
        // Closing ends its subscriptions and keys. The close is done even
        // if they cannot be read again (a role without that read, a
        // failure): the panel then says so, and shows none of the old ones.
        const at = start()
        const before = changes.subscriptions
        try {
          await inScope(() => api.listPlanSubscriptions({ api_id: apiId }), (read) => {
            if (!maySucceed("subscriptions", at)) return
            set((s) => {
              const errors = { ...s.errors }
              delete errors.subscriptions
              return { subscriptions: settle("subscriptions", before, s.subscriptions, read), errors,
                failed: Object.keys(errors).length > 0 }
            })
            succeeded("subscriptions", at)
          })
        } catch (err) {
          if (mine === scope && !isEnvironmentChange(err) && mayFail("subscriptions", at)) {
            failed("subscriptions", at)
            set((s) => ({ subscriptions: [], errors: { ...s.errors, subscriptions: failure(err) }, failed: true }))
          }
        }
      }
      return plan
    },

    reloadPlans: async () => {
      const apiId = get().apiId
      if (!apiId) return
      const mine = scope
      const at = start()
      const before = changes.plans
      try {
        const read = await api.listPlans(apiId)
        if (mine !== scope || !maySucceed("plans", at)) return
        set((s) => {
          const errors = { ...s.errors }
          delete errors.plans
          return { plans: settle("plans", before, s.plans, read), errors, failed: Object.keys(errors).length > 0,
            plansStale: s.plansStale && at < staleAt }
        })
        succeeded("plans", at)
      } catch (err) {
        if (mine !== scope || isEnvironmentChange(err) || !mayFail("plans", at)) return
        if (failure(err) === "forbidden") {
          failed("plans", at)
          set((s) => ({ plans: [], errors: { ...s.errors, plans: "forbidden" }, failed: true, plansStale: false }))
        } else if (wrote < at) {
          staleAt = Math.max(staleAt, at)
          set({ plansStale: true })
        }
      }
    },

    saveOffer: async (planId, offer) => {
      const { apiId, plans } = get()
      const cur = plans.find((p) => p.id === planId)
      if (!apiId || !cur) throw new Error("plan not found")
      return inScope(() => api.patchPlan(apiId, planId, cur.version, offer), (plan) => {
        wrotePlans()
        set((s) => ({ plans: replace(s.plans, plan) }))
      })
    },

    requestSubscription: async (planId, applicationId) =>
      inScope(() => api.requestPlanSubscription({ plan_id: planId, application_id: applicationId }),
        (sub) => { changed("subscriptions"); set((s) => ({ subscriptions: replace(s.subscriptions, sub) })) }),

    decide: async (subscriptionId, action) => {
      const cur = get().subscriptions.find((x) => x.id === subscriptionId)
      if (!cur) throw new Error("subscription not found")
      return inScope(() => api.decidePlanSubscription(subscriptionId, action, cur.version),
        (sub) => { changed("subscriptions"); set((s) => ({ subscriptions: replace(s.subscriptions, sub) })) })
    },

    // A key issued or revoked changes its subscription's version.
    subscriptionChanged: async (subscriptionId, environmentId) => {
      const { apiId, environmentId: here } = get()
      if (!apiId) return
      if (environmentId !== undefined && environmentId !== here) return
      const mine = scope
      const at = start()
      const before = changes.subscriptions
      try {
        await inScope(() => api.listPlanSubscriptions({ api_id: apiId }), (read) => {
          if (!maySucceed("subscriptions", at) || !read.some((x) => x.id === subscriptionId)) return
          set((s) => {
            const errors = { ...s.errors }
            delete errors.subscriptions
            return { subscriptions: settle("subscriptions", before, s.subscriptions, read), errors,
              failed: Object.keys(errors).length > 0 }
          })
          succeeded("subscriptions", at)
        })
      } catch (err) {
        // A read started since that committed says more than this failure.
        if (mine !== scope || isEnvironmentChange(err) || !mayFail("subscriptions", at)) return
        // An outage is the caller's to report. A refusal is the panel's: it
        // empties it, and the key change that led here stands (an issued
        // key is still shown once).
        if (failure(err) !== "forbidden") throw err
        failed("subscriptions", at)
        set((s) => ({ subscriptions: [], errors: { ...s.errors, subscriptions: "forbidden" }, failed: true }))
      }
    },

    // A deployment under plans changes the revisions served: read them again.
    adhere: async (body) => {
      const apiId = get().apiId as string
      const mine = scope
      const adhesion = await api.adhereApi(apiId, body)
      if (mine !== scope) return adhesion
      changed("adhesion")
      set({ adhesion })
      await get().reloadPlans()
      return adhesion
    },

    createApplication: async (body) =>
      inScope(() => api.createPlanApplication(body), (app) => {
        changed("applications")
        set((s) => ({ applications: replace(s.applications, app) }))
      }),

    archiveApplication: async (id) => {
      const cur = get().applications.find((a) => a.id === id)
      if (!cur) throw new Error("application not found")
      return inScope(() => api.archivePlanApplication(id, cur.version), (app) => {
        changed("applications")
        set((s) => ({ applications: replace(s.applications, app) }))
      })
    },
  }
})

// The end of the sign-in session drops what it read and every answer still
// to come, and the pages mount again (session advances): as the session
// that follows, or, with none (ended), reading nothing until one starts.
onSessionEnd((next) => {
  scope++
  reads++
  usePlansStore.setState((s) => ({ ...initial, session: s.session + 1, ended: next === "ended" }))
})

// A switch leaves the scope at once: nothing of the environment left stays
// on screen while the next one is read.
onEnvironmentChange(() => {
  const { apiId } = usePlansStore.getState()
  scope++
  reads++
  usePlansStore.setState({ ...empty, apiId, environmentId: activeEnvironmentId() })
})
