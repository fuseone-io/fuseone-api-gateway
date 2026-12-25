// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DataPlane } from "@/types/data-plane"

/** The control plane records a live stream every minute: a data plane seen
 * within three is connected. */
export const ONLINE_WITHIN_MS = 3 * 60_000
const EXPIRES_SOON_MS = 30 * 86_400_000

export type DataPlaneState = "online" | "offline" | "never" | "revoked" | "expired"

/** Whether a data plane serves the environment's revision: by the revision
 * it reports it applied, never by the one sent. "unknown" for a data plane
 * that does not report. */
export type DataPlaneSync = "in-sync" | "behind" | "unknown"

/** Whether it serves traffic, as far as is known now: connected with a
 * configuration ("serving") or without one ("none"); out of contact, so
 * what it last confirmed is past ("stale"); or it does not report
 * ("unknown"). */
export type DataPlaneTraffic = "serving" | "none" | "stale" | "unknown"

export interface DataPlaneStatus {
  state: DataPlaneState
  inSync: boolean
  sync: DataPlaneSync
  /** The revision it reports it serves, null if it does not report. */
  applied: number | null
  traffic: DataPlaneTraffic
  /** A revision it refused since, and why. */
  refused: { revision: number; error: string } | null
  /** What of the revision it serves could not be built: those resources
   * answer 503 or are left out, the rest is served. */
  errors: string[]
  expiresSoon: boolean
}

export function dataPlaneStatus(dp: DataPlane, revision: number, now: number = Date.now()): DataPlaneStatus {
  const expires = new Date(dp.cert_expires_at).getTime()
  let state: DataPlaneState
  if (dp.revoked_at) state = "revoked"
  else if (expires <= now) state = "expired"
  else if (!dp.last_seen_at) state = "never"
  else state = now - new Date(dp.last_seen_at).getTime() <= ONLINE_WITHIN_MS ? "online" : "offline"
  const applied = dp.applied_revision ?? null
  const sync: DataPlaneSync = applied === null ? "unknown" : applied >= revision ? "in-sync" : "behind"
  const traffic: DataPlaneTraffic =
    applied === null ? "unknown" : state !== "online" ? "stale" : applied > 0 ? "serving" : "none"
  return {
    state,
    inSync: sync === "in-sync",
    sync,
    applied,
    traffic,
    refused: dp.refused_revision > 0 ? { revision: dp.refused_revision, error: dp.apply_error } : null,
    errors: dp.apply_errors ?? [],
    expiresSoon: state !== "revoked" && expires > now && expires - now < EXPIRES_SOON_MS,
  }
}

/** Whether `port` is within `ports`, as --stream-ports takes them
 * ("9100-9199,5432"). */
export function streamPortsInclude(ports: string, port: number): boolean {
  return ports
    .split(",")
    .map((p) => p.trim())
    .filter(Boolean)
    .some((p) => {
      const [from, to = from] = p.split("-").map((n) => Number(n.trim()))
      return port >= from && port <= to
    })
}

/** The data planes in service (connected now or before) that will not open
 * `port` for a stream route: it is not within their --stream-ports. */
export function dataPlanesClosedTo(dataPlanes: DataPlane[], port: number, now: number = Date.now()): string[] {
  return dataPlanes
    .filter((dp) => ["online", "offline"].includes(dataPlaneStatus(dp, 0, now).state))
    .filter((dp) => !streamPortsInclude(dp.stream_ports ?? "", port))
    .map((dp) => dp.name)
}
