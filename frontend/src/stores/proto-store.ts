// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { Proto } from "@/lib/protos"

interface ProtoState {
  protos: Proto[]
  loading: boolean
  /** Whether `protos` was read in this environment. */
  loaded: boolean

  fetchProtos: () => Promise<void>
  /** Creates or replaces the proto `id`. */
  saveProto: (id: string, body: { desc?: string; content: string }) => Promise<Proto>
  deleteProto: (id: string) => Promise<void>
}

const byId = (a: Proto, b: Proto) => a.id.localeCompare(b.id)

const protosRead = latestOnly()

export const useProtoStore = create<ProtoState>((set) => ({
  protos: [],
  loading: false,
  loaded: false,

  fetchProtos: async () => {
    const current = protosRead()
    set({ loading: true })
    try {
      const data = await api.listResource("protos")
      const protos = (data?.list || []).map((node) => node.value as Proto)
      if (current()) set({ protos: protos.sort(byId), loaded: true })
    } catch (err) {
      if (current() && !isEnvironmentChange(err)) throw err
    } finally {
      if (current()) set({ loading: false })
    }
  },

  saveProto: async (id, body) => {
    const res = (await api.updateResource("protos", id, body)) as { value?: Proto } | undefined
    const saved = res?.value ?? { id, ...body }
    set((s) => ({ protos: [...s.protos.filter((p) => p.id !== id), saved].sort(byId) }))
    return saved
  },

  deleteProto: async (id) => {
    await api.deleteResource("protos", id)
    set((s) => ({ protos: s.protos.filter((p) => p.id !== id) }))
  },
}))

// The protos belong to the environment left
onEnvironmentChange(() => useProtoStore.setState({ protos: [], loading: false, loaded: false }))
