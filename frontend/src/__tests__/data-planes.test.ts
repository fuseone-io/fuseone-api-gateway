// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { dataPlaneStatus, dataPlanesClosedTo, streamPortsInclude, ONLINE_WITHIN_MS } from "@/lib/data-planes"
import type { DataPlane } from "@/types/data-plane"

vi.mock("@/lib/api-client", () => ({
  api: { listDataPlanes: vi.fn(), revokeDataPlane: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { useDataPlaneStore } from "@/stores/data-plane-store"

const now = new Date("2026-12-21T12:00:00Z").getTime()
const ago = (ms: number) => new Date(now - ms).toISOString()
const dp = (patch: Partial<DataPlane>): DataPlane => ({
  id: "1",
  environment: "default",
  name: "edge-1",
  cert_serial: "aa",
  cert_expires_at: "2027-12-21T00:00:00Z",
  created_at: ago(86_400_000),
  revoked_at: null,
  last_seen_at: ago(10_000),
  last_revision: 42,
  last_addr: "10.0.0.1:5000",
  version: "0.1.0",
  hostname: "gw-1",
  stream_ports: "",
  applied_revision: 42,
  applied_at: ago(10_000),
  refused_revision: 0,
  apply_error: "",
  apply_errors: [],
  ...patch,
})

describe("stream ports", () => {
  it("reads --stream-ports as the data plane reports it", () => {
    expect(streamPortsInclude("9100-9199,5432", 9100)).toBe(true)
    expect(streamPortsInclude("9100-9199,5432", 9199)).toBe(true)
    expect(streamPortsInclude("9100-9199,5432", 5432)).toBe(true)
    expect(streamPortsInclude("9100-9199,5432", 9200)).toBe(false)
    expect(streamPortsInclude("", 9100)).toBe(false)
  })

  it("names the live data planes that will not open a stream route's port", () => {
    const planes = [
      dp({ name: "edge-1", stream_ports: "9100-9199" }),
      dp({ name: "edge-2", stream_ports: "" }),
      dp({ name: "old", stream_ports: "", revoked_at: ago(1000) }),
      dp({ name: "new", stream_ports: "", last_seen_at: null }),
    ]
    expect(dataPlanesClosedTo(planes, 9100, now)).toEqual(["edge-2"])
    expect(dataPlanesClosedTo(planes, 5432, now)).toEqual(["edge-1", "edge-2"])
    // no data plane: nothing to warn of
    expect(dataPlanesClosedTo([], 9100, now)).toEqual([])
  })
})

describe("dataPlaneStatus", () => {
  it("tells connected, in-sync data planes", () => {
    expect(dataPlaneStatus(dp({}), 42, now)).toEqual({
      state: "online",
      inSync: true,
      sync: "in-sync",
      applied: 42,
      traffic: "serving",
      refused: null,
      errors: [],
      expiresSoon: false,
    })
  })

  it("tells a data plane behind the environment's revision", () => {
    expect(dataPlaneStatus(dp({ last_revision: 40, applied_revision: 40 }), 42, now)).toMatchObject({
      state: "online",
      inSync: false,
      sync: "behind",
    })
  })

  // Sent is not applied: a revision the data plane did not take is not in sync.
  it("goes by the revision applied, not the one sent", () => {
    const s = dataPlaneStatus(
      dp({ last_revision: 42, applied_revision: 41, refused_revision: 42, apply_error: "route r1: bad uri" }),
      42,
      now,
    )
    expect(s).toMatchObject({ inSync: false, sync: "behind", applied: 41, traffic: "serving" })
    expect(s.refused).toEqual({ revision: 42, error: "route r1: bad uri" })
  })

  // Served is not all served: what could not be built answers 503.
  it("tells what of the revision served could not be built", () => {
    const errors = ["route r2: script: timeout_ms must be at least 1"]
    const s = dataPlaneStatus(dp({ apply_errors: errors }), 42, now)
    expect(s).toMatchObject({ inSync: true, traffic: "serving", refused: null, errors })
    // a control plane from before the errors sends none
    expect(dataPlaneStatus(dp({ apply_errors: undefined }), 42, now).errors).toEqual([])
  })

  it("does not claim sync for a data plane that does not report", () => {
    const s = dataPlaneStatus(dp({ applied_revision: null, applied_at: null }), 42, now)
    expect(s).toMatchObject({ inSync: false, sync: "unknown", applied: null, traffic: "unknown" })
  })

  // Serving is only known while connected: what a disconnected data plane
  // last confirmed is past.
  it("claims no traffic for a data plane out of contact", () => {
    const s = dataPlaneStatus(dp({ last_seen_at: ago(ONLINE_WITHIN_MS + 1) }), 42, now)
    expect(s).toMatchObject({ state: "offline", traffic: "stale", applied: 42 })
  })

  it("tells a data plane that serves no configuration yet", () => {
    expect(dataPlaneStatus(dp({ applied_revision: 0 }), 42, now).traffic).toBe("none")
  })

  it("tells offline, never connected, revoked and expired data planes", () => {
    expect(dataPlaneStatus(dp({ last_seen_at: ago(ONLINE_WITHIN_MS + 1) }), 42, now).state).toBe("offline")
    expect(dataPlaneStatus(dp({ last_seen_at: null, last_revision: 0 }), 42, now).state).toBe("never")
    expect(dataPlaneStatus(dp({ revoked_at: ago(1000) }), 42, now).state).toBe("revoked")
    expect(dataPlaneStatus(dp({ cert_expires_at: ago(1000) }), 42, now).state).toBe("expired")
  })

  it("warns when the certificate expires within 30 days", () => {
    const soon = new Date(now + 10 * 86_400_000).toISOString()
    expect(dataPlaneStatus(dp({ cert_expires_at: soon }), 42, now).expiresSoon).toBe(true)
  })
})

describe("useDataPlaneStore", () => {
  beforeEach(() => {
    useDataPlaneStore.setState({ dataPlanes: [], revision: 0, loading: false })
    vi.mocked(api.listDataPlanes).mockReset()
    vi.mocked(api.revokeDataPlane).mockReset()
  })

  it("fetches and revokes", async () => {
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 42, data_planes: [dp({})] })
    await useDataPlaneStore.getState().fetchDataPlanes()
    expect(useDataPlaneStore.getState().revision).toBe(42)
    expect(useDataPlaneStore.getState().dataPlanes).toHaveLength(1)

    vi.mocked(api.revokeDataPlane).mockResolvedValue(undefined)
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 42, data_planes: [dp({ revoked_at: ago(0) })] })
    await useDataPlaneStore.getState().revoke("edge-1")
    expect(api.revokeDataPlane).toHaveBeenCalledWith("edge-1")
    expect(useDataPlaneStore.getState().dataPlanes[0].revoked_at).not.toBeNull()
  })
})
