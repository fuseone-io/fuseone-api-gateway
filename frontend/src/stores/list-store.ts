// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import type { NamedList } from "@/types/list"

interface ListState {
  lists: NamedList[]
  loading: boolean

  fetchAll: () => Promise<void>
  /** Replaces the list with this id. */
  saveList: (list: NamedList) => Promise<NamedList>
  /** Creates a list; fails if its id is in use. */
  createList: (list: NamedList) => Promise<NamedList>
  deleteList: (id: string) => Promise<void>
}

const read = latestOnly()
// Only the latest in-flight read needs the edits completed since it started.
let pending: Map<string, NamedList | null> | null = null

export const useListStore = create<ListState>((set) => ({
  lists: [],
  loading: false,

  fetchAll: async () => {
    const current = read()
    const edits = new Map<string, NamedList | null>()
    pending = edits
    set({ loading: true })
    try {
      const lists = await api.listLists()
      if (current()) {
        const byId = new Map((lists.list || []).map((l) => [l.id, l]))
        for (const [id, edit] of edits) {
          if (edit === null) byId.delete(id)
          else byId.set(id, edit)
        }
        set({ lists: [...byId.values()] })
      }
    } catch (err) {
      // a later read, or another environment, has the say now
      if (current() && !isEnvironmentChange(err)) throw err
    } finally {
      if (pending === edits) pending = null
      if (current()) set({ loading: false })
    }
  },

  saveList: async (list) => {
    const saved = await api.saveList(list)
    pending?.set(saved.id, saved)
    set((s) => ({
      lists: s.lists.some((l) => l.id === saved.id)
        ? s.lists.map((l) => (l.id === saved.id ? saved : l))
        : [...s.lists, saved],
    }))
    return saved
  },

  createList: async (list) => {
    const created = await api.createList(list)
    pending?.set(created.id, created)
    set((s) => ({ lists: [...s.lists.filter((l) => l.id !== created.id), created] }))
    return created
  },

  deleteList: async (id) => {
    await api.deleteList(id)
    pending?.set(id, null)
    set((s) => ({ lists: s.lists.filter((l) => l.id !== id) }))
  },
}))

// The lists belong to the environment left
onEnvironmentChange(() => {
  pending = null
  useListStore.setState({ lists: [], loading: false })
})
