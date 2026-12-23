// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange } from "@/lib/active-environment"
import type { GatewayHealth } from "@/types/environment"

export interface EnvironmentHealth {
  loading: boolean
  data: GatewayHealth | null
}

interface GatewayHealthState {
  /** Each environment's gateway health, by environment id: never mixed. */
  byEnvironment: Record<string, EnvironmentHealth>
  fetchHealth: (environmentId: string) => Promise<void>
}

// The latest read of each environment: an older answer arriving later is dropped.
const reads = new Map<string, number>()

export const useGatewayHealthStore = create<GatewayHealthState>((set) => {
  const update = (id: string, patch: Partial<EnvironmentHealth>) =>
    set((s) => ({
      byEnvironment: {
        ...s.byEnvironment,
        [id]: { ...(s.byEnvironment[id] ?? { loading: false, data: null }), ...patch },
      },
    }))
  return {
    byEnvironment: {},

    fetchHealth: async (id) => {
      const read = (reads.get(id) ?? 0) + 1
      reads.set(id, read)
      const current = () => reads.get(id) === read
      update(id, { loading: true })
      try {
        const data = await api.getEnvironmentHealth(id)
        if (current()) update(id, { loading: false, data })
      } catch (err) {
        if (!current()) return
        if (isEnvironmentChange(err)) update(id, { loading: false })
        else update(id, { loading: false, data: { available: false, message: err instanceof Error ? err.message : String(err) } })
      }
    },
  }
})
