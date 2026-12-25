// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

type Settings = Record<string, unknown> | null | undefined
type Conn = Record<string, unknown> | undefined

/** Which analytics backend credentials are saved. The API never answers
 * them, only `<name>_set`: a field left empty keeps the saved one. */
export function savedSecrets(settings: Settings) {
  const tb = settings?.trace_backend as Record<string, unknown> | undefined
  const mb = settings?.metrics_backend as Record<string, unknown> | undefined
  const ch = (tb?.clickhouse || mb?.clickhouse || settings?.clickhouse) as Conn
  const es = (tb?.elasticsearch || mb?.elasticsearch || settings?.elasticsearch) as Conn
  const prom = mb?.prometheus as Conn
  return {
    clickhouse: ch?.password_set === true,
    elasticsearch: es?.password_set === true,
    elasticsearchKey: es?.api_key_set === true,
    prometheus: prom?.password_set === true,
  }
}
