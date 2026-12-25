// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** The gateway an environment's configuration is written to: an Admin API,
 * or the FuseOne Gateway's control plane alone. */
export type EnvironmentEngine = "apisix" | "fuseone-gw"

export interface Environment {
  id: string
  name: string
  slug: string
  description: string
  color: string
  sort_order: number
  is_default: boolean
  admin_url: string
  control_url: string
  metrics_url: string
  engine?: EnvironmentEngine
  created_by?: string
  created_at: string
  updated_at: string
}

export interface CreateEnvironmentRequest {
  name: string
  slug: string
  description?: string
  color?: string
  admin_url?: string
  api_key?: string
  control_url?: string
  metrics_url?: string
  engine?: EnvironmentEngine
}

export interface UpdateEnvironmentRequest {
  name?: string
  slug?: string
  description?: string
  color?: string
  admin_url?: string
  api_key?: string
  control_url?: string
  metrics_url?: string
  engine?: EnvironmentEngine
}

export interface TestConnectionResult {
  success: boolean
  message: string
  latency_ms?: number
}

/** One metrics URL of an environment and how reading it went. */
export interface GatewayHealthSource {
  url: string
  available: boolean
  engine?: "fuseone-gw" | "apisix"
  message?: string
  latency_ms: number
}

/** fuseone-gw's own figures, added over its metrics URLs. */
export interface GwHealth {
  total_requests: number
  server_errors: number
  /** The highest control plane revision a source serves; null when none
   * reports it (an older fuseone-gw). */
  control_plane_revision: number | null
  reload_errors: number
  stream_connections: number
  logstore_pending: number
}

export interface GatewayHealth {
  available: boolean
  message?: string
  latency_ms?: number
  /** Some metrics URLs answered, others did not. */
  partial?: boolean
  /** fuseone-gw when any metrics URL is one, else apisix. */
  engine?: "fuseone-gw" | "apisix"
  sources?: GatewayHealthSource[]
  gw?: GwHealth
  connections?: {
    active?: number
    reading?: number
    writing?: number
    waiting?: number
    accepted?: number
    handled?: number
  }
  etcd_reachable?: boolean
  shared_memory?: {
    capacity_mb: number
    used_mb: number
    free_mb: number
    used_pct: number
  }
  node?: {
    hostname: string
    version: string
  }
  total_requests?: number
}
