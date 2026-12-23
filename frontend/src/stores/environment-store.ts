// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import type { Environment } from "@/types/environment"
import { api } from "@/lib/api-client"
import { activeEnvironmentId, isEnvironmentChange, setActiveEnvironmentId } from "@/lib/active-environment"

interface EnvironmentState {
  environments: Environment[]
  activeEnvironmentId: string | null
  loading: boolean
  fetchEnvironments: () => Promise<void>
  setActiveEnvironment: (id: string) => void
  activeEnvironment: () => Environment | undefined
}

// The latest read wins. Not reset by a switch, unlike the stores of an
// environment's resources: the list belongs to no environment.
let reads = 0

export const useEnvironmentStore = create<EnvironmentState>((set, get) => ({
  environments: [],
  activeEnvironmentId: activeEnvironmentId(),
  loading: false,

  fetchEnvironments: async () => {
    const mine = ++reads
    set({ loading: true })
    try {
      const envs = await api.listEnvironments()
      if (mine !== reads) return
      set({ environments: envs })

      // If no active env selected or the selected one no longer exists, use default
      const current = get().activeEnvironmentId
      const exists = envs.some((e) => e.id === current)
      if (!exists) {
        const defaultEnv = envs.find((e) => e.is_default)
        const newId = defaultEnv?.id ?? envs[0]?.id ?? null
        set({ activeEnvironmentId: newId })
        setActiveEnvironmentId(newId)
      }
    } catch (err) {
      // a read the switch to the default cancelled, or a newer one replaced:
      // the newer one answers
      if (mine === reads && !isEnvironmentChange(err)) throw err
    } finally {
      if (mine === reads) set({ loading: false })
    }
  },

  setActiveEnvironment: (id: string) => {
    set({ activeEnvironmentId: id })
    setActiveEnvironmentId(id)
  },

  activeEnvironment: () => {
    const { environments, activeEnvironmentId } = get()
    return environments.find((e) => e.id === activeEnvironmentId)
  },
}))
