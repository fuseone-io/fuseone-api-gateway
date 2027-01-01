// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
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
// never kept here: it is shown once, by the dialog that received it.
interface PlansState {
  apiId: string | null
  plans: Plan[]
  subscriptions: PlanSubscription[]
  adhesion: ApiAdhesion | null
  applications: PlanApplication[]
  loading: boolean
  failed: boolean

  reset: () => void
  load: (apiId: string) => Promise<void>
  loadApplications: () => Promise<void>

  createPlan: (body: { slug: string; name: string; security: string; validation: string }) => Promise<Plan>
  planAction: (planId: string, action: "publish" | "deprecate" | "close") => Promise<Plan>
  saveOffer: (planId: string, offer: { name: string; description: string; characteristics: string[] }) => Promise<Plan>

  requestSubscription: (planId: string, applicationId: string) => Promise<PlanSubscription>
  decide: (subscriptionId: string, action: SubscriptionAction) => Promise<PlanSubscription>
  subscriptionChanged: (subscriptionId: string) => Promise<void>

  adhere: (body: AdhereRequest) => Promise<ApiAdhesion>

  createApplication: (body: { slug: string; name: string; description: string }) => Promise<PlanApplication>
  archiveApplication: (id: string) => Promise<PlanApplication>
}

const initial = {
  apiId: null,
  plans: [],
  subscriptions: [],
  adhesion: null,
  applications: [],
  loading: false,
  failed: false,
}

// Only the latest load commits.
let loading = 0

const replace = <T extends { id: string }>(list: T[], item: T) =>
  list.some((x) => x.id === item.id) ? list.map((x) => (x.id === item.id ? item : x)) : [...list, item]

export const usePlansStore = create<PlansState>()((set, get) => ({
  ...initial,

  reset: () => {
    loading++
    set({ ...initial })
  },

  load: async (apiId) => {
    const mine = ++loading
    set({ apiId, loading: true, failed: false })
    try {
      const [plans, subscriptions, adhesion, applications] = await Promise.all([
        api.listPlans(apiId),
        api.listPlanSubscriptions({ api_id: apiId }),
        api.getApiAdhesion(apiId),
        api.listPlanApplications(),
      ])
      if (mine !== loading) return
      set({ plans, subscriptions, adhesion, applications, loading: false })
    } catch {
      if (mine !== loading) return
      set({ loading: false, failed: true })
    }
  },

  loadApplications: async () => {
    const mine = ++loading
    set({ loading: true, failed: false })
    try {
      const applications = await api.listPlanApplications()
      if (mine !== loading) return
      set({ applications, loading: false })
    } catch {
      if (mine !== loading) return
      set({ loading: false, failed: true })
    }
  },

  createPlan: async (body) => {
    const apiId = get().apiId as string
    const plan = await api.createPlan(apiId, body)
    set((s) => ({ plans: replace(s.plans, plan) }))
    return plan
  },

  planAction: async (planId, action) => {
    const { apiId, plans } = get()
    const cur = plans.find((p) => p.id === planId)
    if (!apiId || !cur) throw new Error("plan not found")
    const call = { publish: api.publishPlan, deprecate: api.deprecatePlan, close: api.closePlan }[action]
    const plan = await call(apiId, planId, cur.version)
    set((s) => ({ plans: replace(s.plans, plan) }))
    if (action === "close") {
      // Closing ends its subscriptions and keys.
      const subscriptions = await api.listPlanSubscriptions({ api_id: apiId })
      set({ subscriptions })
    }
    return plan
  },

  saveOffer: async (planId, offer) => {
    const { apiId, plans } = get()
    const cur = plans.find((p) => p.id === planId)
    if (!apiId || !cur) throw new Error("plan not found")
    const plan = await api.patchPlan(apiId, planId, cur.version, offer)
    set((s) => ({ plans: replace(s.plans, plan) }))
    return plan
  },

  requestSubscription: async (planId, applicationId) => {
    const sub = await api.requestPlanSubscription({ plan_id: planId, application_id: applicationId })
    set((s) => ({ subscriptions: replace(s.subscriptions, sub) }))
    return sub
  },

  decide: async (subscriptionId, action) => {
    const cur = get().subscriptions.find((x) => x.id === subscriptionId)
    if (!cur) throw new Error("subscription not found")
    const sub = await api.decidePlanSubscription(subscriptionId, action, cur.version)
    set((s) => ({ subscriptions: replace(s.subscriptions, sub) }))
    return sub
  },

  // A key issued or revoked changes its subscription's version.
  subscriptionChanged: async (subscriptionId) => {
    const apiId = get().apiId
    if (!apiId) return
    const subscriptions = await api.listPlanSubscriptions({ api_id: apiId })
    if (get().apiId === apiId && subscriptions.some((x) => x.id === subscriptionId)) set({ subscriptions })
  },

  adhere: async (body) => {
    const apiId = get().apiId as string
    const adhesion = await api.adhereApi(apiId, body)
    set({ adhesion })
    return adhesion
  },

  createApplication: async (body) => {
    const app = await api.createPlanApplication(body)
    set((s) => ({ applications: replace(s.applications, app) }))
    return app
  },

  archiveApplication: async (id) => {
    const cur = get().applications.find((a) => a.id === id)
    if (!cur) throw new Error("application not found")
    const app = await api.archivePlanApplication(id, cur.version)
    set((s) => ({ applications: replace(s.applications, app) }))
    return app
  },
}))
