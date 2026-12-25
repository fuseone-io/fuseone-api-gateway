// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

type Settings = Record<string, unknown> | null | undefined
type Conn = Record<string, unknown> | undefined

/** A tab of the analytics settings. */
export type Tab = "traces" | "metrics"

/** The tab as the API names its slot. */
export function apiSlot(tab: Tab | string): "trace" | "metrics" {
  return tab === "metrics" ? "metrics" : "trace"
}

/** The saved connections the tab open shows: its own backend's, the other
 * tab's (or the legacy single backend's) where it has none. */
export function slotConnections(settings: Settings, tab: Tab | string = "traces") {
  const tb = settings?.trace_backend as Record<string, unknown> | undefined
  const mb = settings?.metrics_backend as Record<string, unknown> | undefined
  const [own, other] = tab === "metrics" ? [mb, tb] : [tb, mb]
  return {
    clickhouse: (own?.clickhouse || other?.clickhouse || settings?.clickhouse) as Conn,
    elasticsearch: (own?.elasticsearch || other?.elasticsearch || settings?.elasticsearch) as Conn,
    prometheus: mb?.prometheus as Conn,
  }
}

/** Which analytics backend credentials are saved, for the tab open. The
 * API never answers them, only `<name>_set`: a field left empty keeps the
 * saved one. */
export function savedSecrets(settings: Settings, tab: Tab | string = "traces") {
  const { clickhouse: ch, elasticsearch: es, prometheus: prom } = slotConnections(settings, tab)
  return {
    clickhouse: ch?.password_set === true,
    elasticsearch: es?.password_set === true,
    elasticsearchKey: es?.api_key_set === true,
    prometheus: prom?.password_set === true,
  }
}
