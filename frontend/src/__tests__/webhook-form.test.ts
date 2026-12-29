// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import {
  DEFAULT_RETRY_POLICY,
  canRetryDelivery,
  formatBackoff,
  headersToRows,
  parseRetryPolicy,
  rowsToHeaders,
  webhookPayload,
} from "@/lib/webhook-form"

describe("webhook headers", () => {
  it("round-trips a subscription's headers, dropping blank rows", () => {
    const rows = headersToRows({ Authorization: "Bearer t", "X-Team": "billing" })
    expect(rows).toEqual([
      { name: "Authorization", value: "Bearer t" },
      { name: "X-Team", value: "billing" },
    ])
    expect(rowsToHeaders([...rows, { name: " ", value: "" }])).toEqual({
      headers: { Authorization: "Bearer t", "X-Team": "billing" },
    })
    expect(headersToRows(undefined)).toEqual([])
  })

  it("refuses what the API refuses", () => {
    const bad: [string, string, string][] = [
      ["X A", "1", "headerNameInvalid"],
      ["X-A", "1\nX-B: 2", "headerValueInvalid"],
      ["X-A", " padded", "headerValueInvalid"],
      ["X-A", "v".repeat(4097), "headerValueInvalid"],
      ["x-webhook-signature-256", "sha256=0", "headerReserved"],
      ["Content-Type", "text/plain", "headerReserved"],
      ["Proxy-Authorization", "x", "headerReserved"],
      ["", "value", "headerNameInvalid"],
    ]
    for (const [name, value, error] of bad) {
      expect(rowsToHeaders([{ name, value }]), `${name}: ${value}`).toEqual({ error, header: name })
    }
    expect(rowsToHeaders([{ name: "X-A", value: "1" }, { name: "x-a", value: "2" }])).toEqual({
      error: "headerDuplicate",
      header: "x-a",
    })
    const many = Array.from({ length: 33 }, (_, i) => ({ name: `X-H${i}`, value: "v" }))
    expect(rowsToHeaders(many)).toEqual({ error: "headerTooMany" })
    expect(rowsToHeaders(many.slice(0, 32))).toHaveProperty("headers")
  })
})

describe("webhook retry policy", () => {
  it("defaults to four attempts, 10, 30 and 90 seconds apart", () => {
    expect(DEFAULT_RETRY_POLICY).toEqual({ max_attempts: 4, backoff_seconds: [10, 30, 90] })
    expect(formatBackoff(DEFAULT_RETRY_POLICY.backoff_seconds)).toBe("10, 30, 90")
  })

  it("parses the waits as written in the form", () => {
    expect(parseRetryPolicy("3", "5,  60 ,600")).toEqual({ policy: { max_attempts: 3, backoff_seconds: [5, 60, 600] } })
    expect(parseRetryPolicy("1", "10")).toEqual({ policy: { max_attempts: 1, backoff_seconds: [10] } })
  })

  it("refuses what the API refuses", () => {
    for (const attempts of ["0", "21", "2.5", "", "x"]) {
      expect(parseRetryPolicy(attempts, "10"), attempts).toEqual({ error: "retryAttemptsInvalid" })
    }
    for (const waits of ["", "0", "86401", "10,,20", "1.5", "a", Array(21).fill("1").join(",")]) {
      expect(parseRetryPolicy("3", waits), waits).toEqual({ error: "retryBackoffInvalid" })
    }
  })
})

describe("webhook deliveries", () => {
  it("retries a failed or skipped delivery that still has its message", () => {
    expect(canRetryDelivery({ status: "failed" })).toBe(true)
    expect(canRetryDelivery({ status: "skipped", reason: "circuit_open" })).toBe(true)
    expect(canRetryDelivery({ status: "failed", reason: "no_payload" })).toBe(false)
    expect(canRetryDelivery({ status: "pending" })).toBe(false)
    expect(canRetryDelivery({ status: "success" })).toBe(false)
  })
})

const form = {
  url: "https://h.example.com", secret: "", description: "d", is_active: true,
  filter_expression: "", circuit_breaker_threshold: 5,
  headers: { "X-Team": "billing" }, retry_policy: DEFAULT_RETRY_POLICY, ordered: true,
}

describe("webhookPayload", () => {
  it("leaves the secret out when the field is empty, keeping the stored one", () => {
    const p = webhookPayload(form)
    expect(p).not.toHaveProperty("secret")
    expect(p).toMatchObject({ url: "https://h.example.com", description: "d", is_active: true, circuit_breaker_threshold: 5 })
    // The headers, the retry policy and the ordering are sent as the form holds them.
    expect(p).toMatchObject({ headers: { "X-Team": "billing" }, retry_policy: DEFAULT_RETRY_POLICY, ordered: true })
  })

  it("clears a saved filter without replacing the signing secret", () => {
    const p = webhookPayload(form)
    // The API keeps the old filter when the field is omitted.
    expect(p.filter_expression).toBe("")
    expect(p).not.toHaveProperty("secret")
  })

  it("sends a typed secret and filter", () => {
    expect(webhookPayload({ ...form, secret: "s", filter_expression: "value.n > 1" })).toMatchObject({
      secret: "s", filter_expression: "value.n > 1",
    })
  })
})
