// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { formatOrigins, parseOrigins } from "@/lib/websocket-origins"

describe("parseOrigins", () => {
  it("takes one origin per line or separated by commas, without blanks", () => {
    expect(parseOrigins(" https://app.example.com \n\nhttp://localhost:3000, https://b.example.com\r\n")).toEqual([
      "https://app.example.com",
      "http://localhost:3000",
      "https://b.example.com",
    ])
  })

  it("leaves an empty list for an empty field", () => {
    expect(parseOrigins("  \n ")).toEqual([])
  })
})

describe("formatOrigins", () => {
  it("puts one origin per line", () => {
    expect(formatOrigins(["https://a.example.com", "http://localhost:3000"])).toBe(
      "https://a.example.com\nhttp://localhost:3000",
    )
    expect(formatOrigins(undefined)).toBe("")
  })
})
