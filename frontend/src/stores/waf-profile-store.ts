// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { WafProfile, WafTarget } from "@/types/waf-profile"

interface WafProfileState {
  profiles: WafProfile[]
  /** What a profile can name. */
  routes: WafTarget[]
  services: WafTarget[]
  loading: boolean

  fetchAll: () => Promise<void>
  /** Replaces the profile with this id. */
  saveProfile: (profile: WafProfile) => Promise<WafProfile>
  /** Creates a profile; fails if its id is in use. */
  createProfile: (profile: WafProfile) => Promise<WafProfile>
  deleteProfile: (id: string) => Promise<void>
}

type Node = { value?: { id?: string | number; name?: string; uri?: string; uris?: string[]; hosts?: string[] } }

function targets(list: Node[], detail: (v: NonNullable<Node["value"]>) => string): WafTarget[] {
  return list
    .map((n) => n.value)
    .filter((v): v is NonNullable<Node["value"]> => v?.id !== undefined)
    .map((v) => ({ id: String(v.id), label: v.name || String(v.id), detail: detail(v) }))
}

const read = latestOnly()
// Only the latest in-flight list needs the edits completed since it started.
let pending: Map<string, WafProfile | null> | null = null

export const useWafProfileStore = create<WafProfileState>((set) => ({
  profiles: [],
  routes: [],
  services: [],
  loading: false,

  fetchAll: async () => {
    const current = read()
    const edits = new Map<string, WafProfile | null>()
    pending = edits
    set({ loading: true })
    try {
      const [profiles, routes, services] = await Promise.all([
        api.listWafProfiles(),
        api.listResource("routes"),
        api.listResource("services"),
      ])
      if (current()) {
        const byId = new Map((profiles.list || []).map((p) => [p.id, p]))
        for (const [id, edit] of edits) {
          if (edit === null) byId.delete(id)
          else byId.set(id, edit)
        }
        set({
          profiles: [...byId.values()],
          routes: targets((routes.list || []) as Node[], (v) => v.uri || (v.uris || []).join(" ")),
          services: targets((services.list || []) as Node[], (v) => (v.hosts || []).join(" ")),
        })
      }
    } catch (err) {
      // a later read, or another environment, has the say now
      if (current() && !isEnvironmentChange(err)) throw err
    } finally {
      if (pending === edits) pending = null
      if (current()) set({ loading: false })
    }
  },

  saveProfile: async (profile) => {
    const saved = await api.saveWafProfile(profile)
    pending?.set(saved.id, saved)
    set((s) => ({
      profiles: s.profiles.some((p) => p.id === saved.id)
        ? s.profiles.map((p) => (p.id === saved.id ? saved : p))
        : [...s.profiles, saved],
    }))
    return saved
  },

  createProfile: async (profile) => {
    const created = await api.createWafProfile(profile)
    pending?.set(created.id, created)
    set((s) => ({ profiles: [...s.profiles.filter((p) => p.id !== created.id), created] }))
    return created
  },

  deleteProfile: async (id) => {
    await api.deleteWafProfile(id)
    pending?.set(id, null)
    set((s) => ({ profiles: s.profiles.filter((p) => p.id !== id) }))
  },
}))

// The profiles belong to the environment left
onEnvironmentChange(() => {
  pending = null
  useWafProfileStore.setState({ profiles: [], routes: [], services: [], loading: false })
})
