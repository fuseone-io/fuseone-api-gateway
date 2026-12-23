// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import { DEFAULT_FILTERS, logsQuery } from "@/lib/logs"
import type { LogFilters, LogRecord, LogsScanned } from "@/types/logs"

interface LogsState {
  /** Whether the environment has a log engine; null until known. */
  configured: boolean | null
  /** Kept across navigation: the page opens on the last search. */
  filters: LogFilters
  records: LogRecord[]
  nextCursor: string | null
  scanned: LogsScanned | null
  loading: boolean
  error: string | null

  setFilters: (patch: Partial<LogFilters>) => void
  resetFilters: () => void
  checkEngine: () => Promise<void>
  /** A first page with the current filters. */
  search: () => Promise<void>
  /** The page after the last one. */
  loadMore: () => Promise<void>
}

const reads = latestOnly()

export const useLogsStore = create<LogsState>((set, get) => {
  const run = async (more: boolean) => {
    const current = reads()
    const cursor = more ? get().nextCursor : null
    if (more && !cursor) return
    set({ loading: true, error: null })
    try {
      const page = await api.searchLogs(logsQuery(get().filters, Date.now(), cursor ?? undefined))
      if (!current()) return
      set({
        records: more ? [...get().records, ...page.records] : page.records,
        nextCursor: page.next_cursor,
        scanned: page.scanned,
      })
    } catch (err) {
      if (current() && !isEnvironmentChange(err)) {
        set({ error: err instanceof Error ? err.message : String(err) })
      }
    } finally {
      if (current()) set({ loading: false })
    }
  }
  return {
    configured: null,
    filters: DEFAULT_FILTERS,
    records: [],
    nextCursor: null,
    scanned: null,
    loading: false,
    error: null,

    setFilters: (patch) => set({ filters: { ...get().filters, ...patch } }),
    resetFilters: () => set({ filters: DEFAULT_FILTERS }),

    checkEngine: async () => {
      try {
        const e = await api.getCurrentLogEngine()
        set({ configured: e.configured })
      } catch (err) {
        if (!isEnvironmentChange(err)) set({ error: err instanceof Error ? err.message : String(err) })
      }
    },

    search: () => run(false),
    loadMore: () => run(true),
  }
})

// The records belong to the environment left; the filters stay.
onEnvironmentChange(() =>
  useLogsStore.setState({ configured: null, records: [], nextCursor: null, scanned: null, loading: false, error: null }),
)
