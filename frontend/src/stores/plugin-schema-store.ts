// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { jsonSchemaToFormDef } from "@/components/flow/schema-to-form"
import type { PluginFormDef } from "@/lib/plugin-forms"
import { useEnvironmentStore } from "@/stores/environment-store"

// Plugin schemas differ by gateway engine (and version), so the forms made
// from them are kept per environment, its engine and the plugin.
export function schemaKey(plugin: string): string {
  const env = useEnvironmentStore.getState().activeEnvironment()
  const id = env?.id ?? useEnvironmentStore.getState().activeEnvironmentId ?? ""
  return `${id}|${env?.engine ?? "apisix"}|${plugin}`
}

interface PluginSchemaState {
  /** The form made from each schema read; null when there is none. */
  forms: Record<string, PluginFormDef | null>
  loading: Record<string, boolean>
  /** Reads the plugin's schema in the active environment, once. */
  load: (plugin: string) => Promise<void>
}

export const usePluginSchemaStore = create<PluginSchemaState>((set, get) => ({
  forms: {},
  loading: {},

  load: async (plugin) => {
    const key = schemaKey(plugin)
    if (key in get().forms || get().loading[key]) return
    set((s) => ({ loading: { ...s.loading, [key]: true } }))
    let form: PluginFormDef | null = null
    try {
      form = jsonSchemaToFormDef(plugin, await api.getPluginSchema(plugin))
    } catch {
      form = null
    }
    set((s) => {
      const loading = { ...s.loading }
      delete loading[key]
      return { forms: { ...s.forms, [key]: form }, loading }
    })
  },
}))
