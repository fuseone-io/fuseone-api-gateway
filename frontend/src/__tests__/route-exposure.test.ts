// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { routeExposureWarnings } from "@/lib/route-exposure"

describe("routeExposureWarnings", () => {
  it("is quiet for an exact path with methods", () => {
    expect(routeExposureWarnings({ uri: "/users/:id", methods: ["GET"] })).toEqual([])
  })

  it("warns when every method is accepted", () => {
    expect(routeExposureWarnings({ uri: "/users", methods: [] }).map((w) => w.kind)).toEqual(["any-method"])
  })

  it("warns when a wildcard forwards whatever lies under a path", () => {
    const w = routeExposureWarnings({ uri: "/api/*", methods: ["GET"] })
    expect(w.map((x) => x.kind)).toEqual(["wildcard"])
    expect(w[0].message).toContain("/api/")
  })

  it("warns loudest when everything is forwarded", () => {
    for (const uri of ["", "/", "/*"]) {
      const kinds = routeExposureWarnings({ uri, methods: [] }).map((w) => w.kind)
      expect(kinds).toEqual(["everything", "any-method"])
    }
  })

  it("never names the underlying gateway", () => {
    const all = routeExposureWarnings({ uri: "/*", methods: [] })
      .concat(routeExposureWarnings({ uri: "/a/*", methods: [] }))
    for (const w of all) expect(w.message).not.toMatch(/apisix/i)
  })
})
