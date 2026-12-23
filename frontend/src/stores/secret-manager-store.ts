// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { GatewaySecretManager, SaveSecretManagerRequest } from "@/types/api"

interface SecretManagerState {
  managers: GatewaySecretManager[]
  loading: boolean
  /** Whether `managers` was read in this environment. */
  loaded: boolean

  fetchManagers: () => Promise<void>
  /** Adds `<type>/<name>`; fails (409) if it exists. */
  createManager: (type: string, name: string, body: SaveSecretManagerRequest) => Promise<GatewaySecretManager>
  /** Creates or replaces `<type>/<name>`. */
  saveManager: (type: string, name: string, body: SaveSecretManagerRequest) => Promise<GatewaySecretManager>
  deleteManager: (type: string, name: string) => Promise<void>
}

const byId = (a: GatewaySecretManager, b: GatewaySecretManager) => a.id.localeCompare(b.id)

const withManager = (list: GatewaySecretManager[], saved: GatewaySecretManager) =>
  [...list.filter((m) => m.id !== saved.id), saved].sort(byId)

const managersRead = latestOnly()

export const useSecretManagerStore = create<SecretManagerState>((set) => ({
  managers: [],
  loading: false,
  loaded: false,

  fetchManagers: async () => {
    const current = managersRead()
    set({ loading: true })
    try {
      const managers = await api.listSecretManagers()
      if (current()) set({ managers: [...(managers || [])].sort(byId), loaded: true })
    } catch (err) {
      if (current() && !isEnvironmentChange(err)) throw err
    } finally {
      if (current()) set({ loading: false })
    }
  },

  createManager: async (type, name, body) => {
    const saved = await api.createSecretManager(type, name, body)
    set((s) => ({ managers: withManager(s.managers, saved) }))
    return saved
  },

  saveManager: async (type, name, body) => {
    const saved = await api.saveSecretManager(type, name, body)
    set((s) => ({ managers: withManager(s.managers, saved) }))
    return saved
  },

  deleteManager: async (type, name) => {
    await api.deleteSecretManager(type, name)
    set((s) => ({ managers: s.managers.filter((m) => m.id !== `${type}/${name}`) }))
  },
}))

// The managers belong to the environment left
onEnvironmentChange(() => useSecretManagerStore.setState({ managers: [], loading: false, loaded: false }))
