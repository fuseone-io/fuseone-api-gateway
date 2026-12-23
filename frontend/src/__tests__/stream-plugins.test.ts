// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { STREAM_PLUGINS, defaultStreamPluginConfig } from "@/lib/stream-plugins"

describe("stream plugins", () => {
  it("lists the plugins stream routes take", () => {
    expect(STREAM_PLUGINS.map((p) => p.name)).toEqual([
      "ip-restriction",
      "limit-conn",
      "mqtt-proxy",
      "traffic-split",
      "syslog",
    ])
  })

  it("starts traffic-split with a weighted rule", () => {
    const conf = defaultStreamPluginConfig("traffic-split") as {
      rules: { weighted_upstreams: { weight: number }[] }[]
    }
    expect(conf.rules[0].weighted_upstreams.map((w) => w.weight)).toEqual([1, 1])
  })

  it("starts syslog with a log format: stream connections have no default entry", () => {
    const conf = defaultStreamPluginConfig("syslog")
    expect(conf.log_format).toMatchObject({ status: "$status", protocol: "$protocol" })
  })

  it("starts an unknown plugin empty", () => {
    expect(defaultStreamPluginConfig("nope")).toEqual({})
  })

  it("never names the engine in the texts", () => {
    for (const p of STREAM_PLUGINS) {
      expect(`${p.label} ${p.description}`).not.toMatch(/apisix/i)
    }
  })
})
