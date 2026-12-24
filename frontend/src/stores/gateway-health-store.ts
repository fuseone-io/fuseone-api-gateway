// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { environmentGeneration, isEnvironmentChange } from "@/lib/active-environment"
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

// The read under way of each environment, with the environment switch it
// started in: a second ask joins it, so a read slower than the refresh is
// never thrown away by the next; one cut by a switch is not joined.
interface Read {
  generation: number
  done: Promise<void>
}
const reads = new Map<string, Read>()

export const useGatewayHealthStore = create<GatewayHealthState>((set) => {
  const update = (id: string, patch: Partial<EnvironmentHealth>) =>
    set((s) => ({
      byEnvironment: {
        ...s.byEnvironment,
        [id]: { ...(s.byEnvironment[id] ?? { loading: false, data: null }), ...patch },
      },
    }))
  const start = (id: string): Read => {
    const read = { generation: environmentGeneration() } as Read
    const current = () => reads.get(id) === read
    read.done = (async () => {
      update(id, { loading: true })
      try {
        const data = await api.getEnvironmentHealth(id)
        if (current()) update(id, { loading: false, data })
      } catch (err) {
        if (!current()) return
        if (isEnvironmentChange(err)) update(id, { loading: false })
        else update(id, { loading: false, data: { available: false, message: err instanceof Error ? err.message : String(err) } })
      } finally {
        if (current()) reads.delete(id)
      }
    })()
    return read
  }
  return {
    byEnvironment: {},

    fetchHealth: (id) => {
      let r = reads.get(id)
      if (!r || r.generation !== environmentGeneration()) {
        r = start(id)
        reads.set(id, r)
      }
      return r.done
    },
  }
})
