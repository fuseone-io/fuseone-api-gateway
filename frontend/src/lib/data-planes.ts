import type { DataPlane } from "@/types/data-plane"

/** The control plane records a live stream every minute: a data plane seen
 * within three is connected. */
export const ONLINE_WITHIN_MS = 3 * 60_000
const EXPIRES_SOON_MS = 30 * 86_400_000

export type DataPlaneState = "online" | "offline" | "never" | "revoked" | "expired"

export function dataPlaneStatus(
  dp: DataPlane,
  revision: number,
  now: number = Date.now(),
): { state: DataPlaneState; inSync: boolean; expiresSoon: boolean } {
  const expires = new Date(dp.cert_expires_at).getTime()
  let state: DataPlaneState
  if (dp.revoked_at) state = "revoked"
  else if (expires <= now) state = "expired"
  else if (!dp.last_seen_at) state = "never"
  else state = now - new Date(dp.last_seen_at).getTime() <= ONLINE_WITHIN_MS ? "online" : "offline"
  return {
    state,
    inSync: dp.last_revision >= revision,
    expiresSoon: state !== "revoked" && expires > now && expires - now < EXPIRES_SOON_MS,
  }
}
