// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { PLUGIN_DOCS } from "@/lib/plugin-docs"

describe("cache plugin docs", () => {
  it("explain graphql-proxy-cache and its purge route without naming the engine", () => {
    const doc = PLUGIN_DOCS["graphql-proxy-cache"]
    expect(doc).toBeDefined()
    const text = JSON.stringify(doc)
    expect(text).toContain("mutation")
    expect(text).toContain("/apisix/plugin/graphql-proxy-cache/")
    // the purge path is a wire path; outside it the product is "API Gateway"
    expect(text.replaceAll("/apisix/plugin/", "").replaceAll("Apisix-Cache", "")).not.toMatch(/apisix/i)
  })

  it("public-api lists only what the gateway exposes", () => {
    const text = JSON.stringify(PLUGIN_DOCS["public-api"])
    expect(text).toContain("graphql-proxy-cache")
    expect(text).not.toContain("jwt/sign")
  })
})
