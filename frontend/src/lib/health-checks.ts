// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { ApiDefinition } from "@/types/api"

export type UpstreamChecks = NonNullable<ApiDefinition["endpoint"]["checks"]>
type Active = NonNullable<UpstreamChecks["active"]>
type Passive = NonNullable<UpstreamChecks["passive"]>

/** What a new active check starts with: probe /health every 15 s while
 * healthy, every 5 s while not. */
export const DEFAULT_ACTIVE_CHECK: Active = {
  type: "http",
  http_path: "/health",
  timeout: 2,
  concurrency: 1,
  healthy: { interval: 15, successes: 2 },
  unhealthy: { interval: 5, http_failures: 3 },
}

export const DEFAULT_PASSIVE_CHECK: Passive = {
  type: "http",
  unhealthy: { http_failures: 3, tcp_failures: 3, timeouts: 3 },
}

/** Turns the active check on (with defaults) or off. Without an active check
 * the gateway refuses the passive one, so turning it off removes both. */
export function withActiveCheck(checks: UpstreamChecks | undefined, on: boolean): UpstreamChecks | undefined {
  if (!on) return undefined
  return { ...checks, active: checks?.active ?? DEFAULT_ACTIVE_CHECK }
}

/** Turns the passive check on (with defaults) or off. It needs an active
 * check: without one nothing changes. */
export function withPassiveCheck(checks: UpstreamChecks | undefined, on: boolean): UpstreamChecks | undefined {
  if (!checks?.active) return checks
  if (!on) return { active: checks.active }
  return { ...checks, passive: checks.passive ?? DEFAULT_PASSIVE_CHECK }
}
