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

// The read under way of each environment: a second asks join it, so a
// read slower than the refresh is never thrown away by the next.
const reads = new Map<string, Promise<void>>()

export const useGatewayHealthStore = create<GatewayHealthState>((set) => {
  const update = (id: string, patch: Partial<EnvironmentHealth>) =>
    set((s) => ({
      byEnvironment: {
        ...s.byEnvironment,
        [id]: { ...(s.byEnvironment[id] ?? { loading: false, data: null }), ...patch },
      },
    }))
  const read = async (id: string) => {
    update(id, { loading: true })
    try {
      const data = await api.getEnvironmentHealth(id)
      update(id, { loading: false, data })
    } catch (err) {
      if (isEnvironmentChange(err)) update(id, { loading: false })
      else update(id, { loading: false, data: { available: false, message: err instanceof Error ? err.message : String(err) } })
    } finally {
      reads.delete(id)
    }
  }
  return {
    byEnvironment: {},

    fetchHealth: (id) => {
      let r = reads.get(id)
      if (!r) {
        r = read(id)
        reads.set(id, r)
      }
      return r
    },
  }
})
