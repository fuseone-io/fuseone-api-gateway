// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { countNodes, dataPlaneSummary, healthTone } from "@/lib/upstream-health"
import type { UpstreamHealthNode } from "@/types/apisix"

const node = (extra: Partial<UpstreamHealthNode>): UpstreamHealthNode => ({
  ip: "10.0.0.1", port: 80, status: "healthy",
  counter: { success: 0, http_failure: 0, tcp_failure: 0, timeout_failure: 0 },
  ...extra,
})

describe("healthTone", () => {
  it("tells healthy, partly healthy and unhealthy nodes apart", () => {
    expect(healthTone("healthy")).toBe("healthy")
    expect(healthTone("mostly_healthy")).toBe("degraded")
    expect(healthTone("mostly_unhealthy")).toBe("degraded")
    expect(healthTone("unhealthy")).toBe("unhealthy")
  })
})

describe("dataPlaneSummary", () => {
  it("counts the data planes that find the node healthy", () => {
    expect(dataPlaneSummary(node({
      status: "mostly_healthy",
      data_planes: [
        { name: "edge-1", status: "healthy" },
        { name: "edge-2", status: "unhealthy" },
        { name: "edge-3", status: "mostly_healthy" },
      ],
    }))).toEqual({ healthy: 1, total: 3, detail: "edge-1: healthy · edge-2: unhealthy · edge-3: mostly_healthy" })
  })

  it("says nothing for one data plane or the API Gateway's own checks", () => {
    expect(dataPlaneSummary(node({ data_planes: [{ name: "edge-1", status: "healthy" }] }))).toBeNull()
    expect(dataPlaneSummary(node({}))).toBeNull()
  })
})

describe("countNodes", () => {
  it("keeps partly healthy nodes apart from healthy and unhealthy ones", () => {
    const checkers = [
      { name: "/apisix/upstreams/1", type: "http" as const, nodes: [
        node({ status: "healthy" }), node({ status: "mostly_healthy" }),
        node({ status: "mostly_unhealthy" }), node({ status: "unhealthy" }),
      ] },
      { name: "/apisix/upstreams/2", type: "http" as const, nodes: {} },
    ]
    expect(countNodes(checkers)).toEqual({ total: 4, healthy: 1, degraded: 2, unhealthy: 1 })
  })
})
