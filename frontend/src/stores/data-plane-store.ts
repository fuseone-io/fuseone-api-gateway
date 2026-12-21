import { create } from "zustand"
import { api } from "@/lib/api-client"
import { onEnvironmentChange } from "@/lib/active-environment"
import type { DataPlane } from "@/types/data-plane"

interface DataPlaneState {
  dataPlanes: DataPlane[]
  /** The environment's current configuration revision. */
  revision: number
  loading: boolean

  fetchDataPlanes: () => Promise<void>
  revoke: (name: string) => Promise<void>
}

export const useDataPlaneStore = create<DataPlaneState>((set, get) => ({
  dataPlanes: [],
  revision: 0,
  loading: false,

  fetchDataPlanes: async () => {
    set({ loading: true })
    try {
      const res = await api.listDataPlanes()
      set({ dataPlanes: res.data_planes || [], revision: res.revision })
    } finally {
      set({ loading: false })
    }
  },

  revoke: async (name) => {
    await api.revokeDataPlane(name)
    await get().fetchDataPlanes()
  },
}))

// The data planes belong to the environment left
onEnvironmentChange(() => useDataPlaneStore.setState({ dataPlanes: [], revision: 0, loading: false }))
