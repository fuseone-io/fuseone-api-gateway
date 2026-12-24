// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { DataPlane } from "@/types/data-plane"

interface DataPlaneState {
  dataPlanes: DataPlane[]
  /** The environment's current configuration revision. */
  revision: number
  loading: boolean
  /** Why the last read failed; null once a read succeeds. */
  error: string | null
  /** When the list was last read (ms), null before the first read. */
  loadedAt: number | null

  fetchDataPlanes: () => Promise<void>
  revoke: (name: string) => Promise<void>
}

const dataPlanesRead = latestOnly()

export const useDataPlaneStore = create<DataPlaneState>((set, get) => ({
  dataPlanes: [],
  revision: 0,
  loading: false,
  error: null,
  loadedAt: null,

  fetchDataPlanes: async () => {
    const current = dataPlanesRead()
    set({ loading: true })
    try {
      const res = await api.listDataPlanes()
      if (current()) set({ dataPlanes: res.data_planes || [], revision: res.revision, error: null, loadedAt: Date.now() })
    } catch (err) {
      if (current() && !isEnvironmentChange(err)) {
        set({ error: err instanceof Error ? err.message : String(err) })
        throw err
      }
    } finally {
      if (current()) set({ loading: false })
    }
  },

  revoke: async (name) => {
    await api.revokeDataPlane(name)
    await get().fetchDataPlanes()
  },
}))

// The data planes belong to the environment left
onEnvironmentChange(() =>
  useDataPlaneStore.setState({ dataPlanes: [], revision: 0, loading: false, error: null, loadedAt: null }),
)
