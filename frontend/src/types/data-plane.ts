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
}

export interface DataPlaneList {
  /** The environment's current configuration revision. */
  revision: number
  data_planes: DataPlane[]
}
