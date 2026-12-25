// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { canSaveEnvironment, engineOf, ENGINES, usesAdminApi } from "@/lib/environments"
import en from "@/i18n/messages/en.json"
import pt from "@/i18n/messages/pt-BR.json"

describe("environment engines", () => {
  it("environments without an engine are on the Admin API", () => {
    expect(engineOf({})).toBe("apisix")
    expect(engineOf({ engine: "fuseone-gw" })).toBe("fuseone-gw")
  })

  it("only the Admin API engine asks for its URLs", () => {
    expect(usesAdminApi("apisix")).toBe(true)
    expect(usesAdminApi("fuseone-gw")).toBe(false)
  })

  it("an environment saves with a name, and an Admin URL when it needs one", () => {
    expect(canSaveEnvironment({ name: "", engine: "fuseone-gw", adminUrl: "" })).toBe(false)
    expect(canSaveEnvironment({ name: "Prod", engine: "fuseone-gw", adminUrl: "" })).toBe(true)
    expect(canSaveEnvironment({ name: "Prod", engine: "apisix", adminUrl: "" })).toBe(false)
    expect(canSaveEnvironment({ name: "Prod", engine: "apisix", adminUrl: "http://gw:9180" })).toBe(true)
  })

  it("every engine is labelled in both languages, never by the product name", () => {
    for (const e of ENGINES) {
      for (const msgs of [en, pt]) {
        const env = (msgs as { settings: { environments: Record<string, string> } }).settings.environments
        expect(env[e.label], e.label).toBeTruthy()
        expect(env[e.hint], e.hint).toBeTruthy()
        expect(env[e.label] + env[e.hint]).not.toMatch(/apisix/i)
      }
    }
  })
})

describe("global policies", () => {
  it("are platform flows on the FuseOne Gateway", async () => {
    const { globalPoliciesAreFlows } = await import("@/lib/environments")
    expect(globalPoliciesAreFlows({ engine: "fuseone-gw" })).toBe(true)
    expect(globalPoliciesAreFlows({ engine: "apisix" })).toBe(false)
    expect(globalPoliciesAreFlows({})).toBe(false)
    expect(globalPoliciesAreFlows(undefined)).toBe(false)
  })
})
