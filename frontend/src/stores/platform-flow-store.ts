// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { PlatformFlow } from "@/types/platform-flow"

interface PlatformFlowState {
  flows: PlatformFlow[]
  loading: boolean

  fetchFlows: () => Promise<void>
  /** Replaces the flow with this id. */
  saveFlow: (flow: PlatformFlow) => Promise<PlatformFlow>
  /** Creates a flow; fails if its id is in use. */
  createFlow: (flow: PlatformFlow) => Promise<PlatformFlow>
  deleteFlow: (id: string) => Promise<void>
}

const flowsRead = latestOnly()

export const usePlatformFlowStore = create<PlatformFlowState>((set) => ({
  flows: [],
  loading: false,

  fetchFlows: async () => {
    const current = flowsRead()
    set({ loading: true })
    try {
      const res = await api.listPlatformFlows()
      if (current()) set({ flows: res.list || [] })
    } catch (err) {
      // a later read, or another environment, has the say now
      if (current() && !isEnvironmentChange(err)) throw err
    } finally {
      if (current()) set({ loading: false })
    }
  },

  saveFlow: async (flow) => {
    const saved = await api.savePlatformFlow(flow)
    set((s) => ({
      flows: s.flows.some((f) => f.id === saved.id)
        ? s.flows.map((f) => (f.id === saved.id ? saved : f))
        : [...s.flows, saved],
    }))
    return saved
  },

  createFlow: async (flow) => {
    const created = await api.createPlatformFlow(flow)
    set((s) => ({ flows: [...s.flows.filter((f) => f.id !== created.id), created] }))
    return created
  },

  deleteFlow: async (id) => {
    await api.deletePlatformFlow(id)
    set((s) => ({ flows: s.flows.filter((f) => f.id !== id) }))
  },
}))

// The flows belong to the environment left
onEnvironmentChange(() => usePlatformFlowStore.setState({ flows: [], loading: false }))
