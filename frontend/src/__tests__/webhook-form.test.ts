// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { webhookPayload } from "@/lib/webhook-form"

const form = {
  url: "https://h.example.com", secret: "", description: "d", is_active: true,
  filter_expression: "", circuit_breaker_threshold: 5,
}

describe("webhookPayload", () => {
  it("leaves the secret out when the field is empty, keeping the stored one", () => {
    const p = webhookPayload(form)
    expect(p).not.toHaveProperty("secret")
    expect(p).not.toHaveProperty("filter_expression")
    expect(p).toMatchObject({ url: "https://h.example.com", description: "d", is_active: true, circuit_breaker_threshold: 5 })
  })

  it("sends a typed secret and filter", () => {
    expect(webhookPayload({ ...form, secret: "s", filter_expression: "value.n > 1" })).toMatchObject({
      secret: "s", filter_expression: "value.n > 1",
    })
  })
})
