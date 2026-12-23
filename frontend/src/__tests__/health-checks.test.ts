// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { DEFAULT_ACTIVE_CHECK, DEFAULT_PASSIVE_CHECK, withActiveCheck, withPassiveCheck } from "@/lib/health-checks"

describe("upstream health checks", () => {
  it("an active check comes with defaults and goes with the passive one", () => {
    const on = withActiveCheck(undefined, true)
    expect(on).toEqual({ active: DEFAULT_ACTIVE_CHECK })
    const both = withPassiveCheck(on, true)
    expect(both).toEqual({ active: DEFAULT_ACTIVE_CHECK, passive: DEFAULT_PASSIVE_CHECK })
    // the gateway refuses passive checks without an active one
    expect(withActiveCheck(both, false)).toBeUndefined()
  })

  it("a passive check needs an active one", () => {
    expect(withPassiveCheck(undefined, true)).toBeUndefined()
    const both = withPassiveCheck(withActiveCheck(undefined, true), true)
    expect(withPassiveCheck(both, false)).toEqual({ active: DEFAULT_ACTIVE_CHECK })
  })
})
