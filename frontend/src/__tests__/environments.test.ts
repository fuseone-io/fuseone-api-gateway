// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import * as environments from "@/lib/environments"
import { canSaveEnvironment, globalPoliciesAreFlows } from "@/lib/environments"

describe("environments", () => {
  it("save with a name alone: every environment runs on the API Gateway's control plane", () => {
    expect(canSaveEnvironment({ name: "" })).toBe(false)
    expect(canSaveEnvironment({ name: "  " })).toBe(false)
    expect(canSaveEnvironment({ name: "Prod" })).toBe(true)
  })

  it("offer no engine to choose", () => {
    expect("ENGINES" in environments).toBe(false)
    expect("usesAdminApi" in environments).toBe(false)
    expect("engineOf" in environments).toBe(false)
  })
})

describe("global policies", () => {
  it("are platform flows in every environment", () => {
    expect(globalPoliciesAreFlows({})).toBe(true)
    expect(globalPoliciesAreFlows({ engine: "fuseone-gw" })).toBe(true)
  })

  it("wait for the environment to load", () => {
    expect(globalPoliciesAreFlows(undefined)).toBe(false)
  })
})
