// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"

import { currentEnvironment, deploymentIn, deployedEnvironments, promotionTargets } from "@/lib/event-api-deployments"
import type { Environment } from "@/types/environment"
import type { EventApiDeployment } from "@/types/event-api"

const env = (id: string, sort_order: number, is_default = false): Environment => ({
  id, name: id, slug: id, description: "", color: "#000", sort_order, is_default, metrics_url: "",
  created_at: "", updated_at: "",
})
const dep = (environment_id: string): EventApiDeployment => ({
  id: `d-${environment_id}`, event_api_id: "ea", environment_id, route_ids: [],
  snapshot: {
    context_path: "/events", slug: "orders", plugins: {},
    rest_produce: false, rest_consume: false, sse_enabled: false, websocket_enabled: false,
  },
  deployed_at: "2026-12-28T10:00:00Z", updated_at: "2026-12-28T10:00:00Z", outdated: false,
})
const envs = [env("prod", 2), env("dev", 0, true), env("staging", 1)]

describe("event API deployments", () => {
  it("works on the active environment, or the default one", () => {
    expect(currentEnvironment(envs, "staging")?.id).toBe("staging")
    expect(currentEnvironment(envs, null)?.id).toBe("dev")
    expect(currentEnvironment(envs, "gone")?.id).toBe("dev")
    expect(currentEnvironment([], null)).toBeUndefined()
  })

  it("finds the deployment of an environment", () => {
    const deployments = [dep("dev"), dep("prod")]
    expect(deploymentIn(deployments, "prod")?.id).toBe("d-prod")
    expect(deploymentIn(deployments, "staging")).toBeUndefined()
    expect(deploymentIn(undefined, "dev")).toBeUndefined()
  })

  it("lists the environments it is deployed in, in their order", () => {
    expect(deployedEnvironments([dep("prod"), dep("dev"), dep("removed")], envs).map((e) => e.env.id)).toEqual(["dev", "prod"])
  })

  it("promotes to every other environment, in their order", () => {
    expect(promotionTargets(envs, "staging").map((e) => e.id)).toEqual(["dev", "prod"])
  })
})
