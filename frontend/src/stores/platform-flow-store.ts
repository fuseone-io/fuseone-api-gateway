import { create } from "zustand"
import { api } from "@/lib/api-client"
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

export const usePlatformFlowStore = create<PlatformFlowState>((set) => ({
  flows: [],
  loading: false,

  fetchFlows: async () => {
    set({ loading: true })
    try {
      const res = await api.listPlatformFlows()
      set({ flows: res.list || [] })
    } finally {
      set({ loading: false })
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
