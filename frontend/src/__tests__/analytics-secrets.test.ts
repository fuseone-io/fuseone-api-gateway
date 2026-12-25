// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { savedSecrets, slotConnections, apiSlot } from "@/lib/analytics-secrets"

describe("analytics backend credentials", () => {
  it("tells which are saved, never their values", () => {
    expect(
      savedSecrets({
        trace_backend: { clickhouse: { addr: "c", password_set: true }, elasticsearch: { api_key_set: true, password_set: false } },
        metrics_backend: { prometheus: { url: "p", password_set: true } },
      }),
    ).toEqual({ clickhouse: true, elasticsearch: false, elasticsearchKey: true, prometheus: true })
  })

  it("is none saved without settings", () => {
    expect(savedSecrets(null)).toEqual({ clickhouse: false, elasticsearch: false, elasticsearchKey: false, prometheus: false })
  })

  const both = {
    trace_backend: { type: "elasticsearch", elasticsearch: { addresses: ["t"], api_key_set: true } },
    metrics_backend: { type: "elasticsearch", elasticsearch: { addresses: ["m"], username: "u", password_set: true }, prometheus: undefined },
  }

  it("takes the connections of the tab open, the other's where it has none", () => {
    expect(slotConnections(both, "metrics").elasticsearch?.addresses).toEqual(["m"])
    expect(slotConnections(both, "traces").elasticsearch?.addresses).toEqual(["t"])
    const traceOnly = { trace_backend: { clickhouse: { addr: "c" } }, metrics_backend: { type: "postgresql" } }
    expect(slotConnections(traceOnly, "metrics").clickhouse?.addr).toBe("c")
    expect(slotConnections({ clickhouse: { addr: "legacy" } }, "metrics").clickhouse?.addr).toBe("legacy")
  })

  it("tells the secrets saved for the tab open", () => {
    expect(savedSecrets(both, "metrics")).toMatchObject({ elasticsearch: true, elasticsearchKey: false })
    expect(savedSecrets(both, "traces")).toMatchObject({ elasticsearch: false, elasticsearchKey: true })
  })

  it("names the tab as the API does", () => {
    expect(apiSlot("traces")).toBe("trace")
    expect(apiSlot("metrics")).toBe("metrics")
  })
})
