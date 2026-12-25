// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** A fuseone-gw data plane registered with the control plane. */
export interface DataPlane {
  id: string
  environment: string
  name: string
  cert_serial: string
  cert_expires_at: string
  created_at: string
  revoked_at: string | null
  /** Last contact: a snapshot sent, or the stream's heartbeat (every minute). */
  last_seen_at: string | null
  last_revision: number
  last_addr: string
  version: string
  hostname: string
  /** The ports it may open for stream routes, TCP or UDP (its
   * --stream-ports and --stream-udp-ports, e.g. "9100-9199,5432"); empty
   * when it opens none. */
  stream_ports: string
  /** The control plane revision it reports it serves; null until it
   * reports (data planes from before the report never do). */
  applied_revision: number | null
  applied_at: string | null
  /** The last revision it refused (0: none since it served one), and why:
   * it goes on serving the previous one. */
  refused_revision: number
  apply_error: string
  /** What of the revision it serves it could not build, one line each
   * ("route r1: script: ..."): those resources answer 503 or are left out,
   * the rest is served. Absent from control planes that predate it. */
  apply_errors?: string[]
  /** The GeoIP database it reports it uses (empty: none). Absent from
   * control planes that predate it. */
  geoip?: import("./geoip").GeoipInUse
}

export interface DataPlaneList {
  /** The environment's current configuration revision. */
  revision: number
  data_planes: DataPlane[]
}
