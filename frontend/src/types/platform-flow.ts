// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** A platform flow: policies the gateway runs on every matching route,
 * before (`pre`) or after (`post`) the route's own. Routes cannot override
 * nor disable them. */
export interface PlatformFlow {
  id: string
  name?: string
  desc?: string
  /** 1 enabled (default), 0 disabled. */
  status?: number
  /** Higher runs first; ties by id. */
  priority?: number
  stage?: "pre" | "post"
  /** Conditions; empty means any. */
  uris?: string[]
  hosts?: string[]
  methods?: string[]
  vars?: unknown[]
  plugins: Record<string, unknown>
  /** The platform's own flow (request id, metrics, tracing): read-only. */
  system?: boolean
}

export interface PlatformFlowList {
  list: PlatformFlow[]
  total: number
}
