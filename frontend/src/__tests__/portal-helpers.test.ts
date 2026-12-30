// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { planChoices, planLabel, portalSubscriptionOf } from "@/lib/portal"

describe("planChoices", () => {
  it("lists the environment's groups, numbered in the order offered", () => {
    expect(planChoices([{ id: "gold", desc: "Gold" }, { id: "silver" }], ["silver", "gold"])).toEqual([
      { id: "gold", label: "Gold", offered: true, position: 2, missing: false },
      { id: "silver", label: "silver", offered: true, position: 1, missing: false },
    ])
  })
  it("keeps offered plans the environment does not have, marked", () => {
    expect(planChoices([{ id: "gold" }], ["bronze"])).toEqual([
      { id: "gold", label: "gold", offered: false, position: 0, missing: false },
      { id: "bronze", label: "bronze", offered: true, position: 1, missing: true },
    ])
  })
  it("skips groups without an id", () => {
    expect(planChoices([{ desc: "nameless" }], [])).toEqual([])
  })
})

describe("planLabel", () => {
  it("names a plan by its group's description, else its id", () => {
    const groups = [{ id: "gold", desc: "Gold" }, { id: "silver" }]
    expect(planLabel("gold", groups)).toBe("Gold")
    expect(planLabel("silver", groups)).toBe("silver")
    expect(planLabel("bronze", groups)).toBe("bronze")
  })
})

describe("portalSubscriptionOf", () => {
  it("is the subscription a portal consumer belongs to", () => {
    expect(portalSubscriptionOf({ username: "dev-1", labels: { _fuseone_subscription: "s1" } })).toBe("s1")
  })
  it("is null for a consumer the console manages", () => {
    expect(portalSubscriptionOf({ username: "ops" })).toBeNull()
    expect(portalSubscriptionOf({ username: "ops", labels: { team: "a" } })).toBeNull()
    expect(portalSubscriptionOf({ username: "ops", labels: { _fuseone_subscription: "" } })).toBeNull()
    expect(portalSubscriptionOf(null)).toBeNull()
  })
})
