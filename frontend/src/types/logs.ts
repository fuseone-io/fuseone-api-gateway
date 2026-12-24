// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** An access log record, as the log store keeps it. */
export interface LogRecord {
  id: string
  time: string
  kind: "http" | "stream"
  route_id: string | null
  service_id: string | null
  consumer: string | null
  method: string | null
  host: string | null
  uri: string | null
  status: number
  client_ip: string
  protocol: string
  upstream_addr: string | null
  upstream_status: number | null
  latency_ms: number
  upstream_latency_ms: number | null
  request_bytes: number
  response_bytes: number
  user_agent: string | null
  trace_id: string | null
  span_id: string | null
  /** What the WAF found, when a profile inspected the request. */
  waf?: WafVerdict | null
  /** What the request's http-callout calls did. */
  callouts?: CalloutEvent[] | null
}

export type CalloutOutcome = "ok" | "rejected" | "failed" | "failed_ignored" | "dispatched"

/** One http-callout call, as the gateway records it. */
export interface CalloutEvent {
  event: CalloutOutcome
  /** The configured URL, without its query, fragment and credentials. */
  url: string
  duration_ms: number
  status?: number
  cached?: boolean
  /** The status the request was answered with. */
  rejected_with?: number
  /** The start of the answer that refused the request. */
  body?: string
  error?: string
  timeout?: boolean
  /** The setting that let a failed call's request through. */
  swallowed_by?: string
}

/** The WAF's verdict on a request. */
export interface WafVerdict {
  profile: string | null
  verdict: "pass" | "detected" | "blocked"
  /** The logged rules matched. */
  rules: { id: number; msg: string }[]
}

/** What a page cost the log engine. */
export interface LogsScanned {
  hours: number
  files: number
  row_groups: number
  row_groups_skipped: number
  rows: number
}

export interface LogsPage {
  records: LogRecord[]
  next_cursor: string | null
  scanned: LogsScanned
}

export type LogRange = "15m" | "1h" | "6h" | "24h" | "7d"

export interface LogFilters {
  range: LogRange
  route_id: string
  consumer: string
  status: string
  method: string
  client_ip: string
  trace_id: string
  q: string
  /** An outcome some callout of the request had, or "events". */
  callout: string
}

export type LogEngineType = "none" | "logstore"

/** An environment's log engine, as the console sees it (never its token). */
export interface LogEngine {
  engine: LogEngineType
  url: string
  store_environment: string
  has_token: boolean
  updated_at?: string
}

export interface LogEngineInput {
  engine: LogEngineType
  url: string
  store_environment: string
  token?: string
  clear_token?: boolean
}

export interface LogEngineTestResult {
  success: boolean
  message: string
  latency_ms: number
  environments?: string[]
}

export interface CurrentLogEngine {
  environment_id: string
  engine: LogEngineType
  configured: boolean
}
