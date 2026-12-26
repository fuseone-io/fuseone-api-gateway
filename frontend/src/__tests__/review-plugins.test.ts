// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from "vitest"
import { readFileSync } from "node:fs"
import { resolve } from "node:path"
import { fetchAllPlugins, getDefaultPlugins } from "@/lib/plugin-registry"
import { unsupportedPolicyWarning } from "@/lib/unsupported-plugins"

vi.mock("@/lib/api-client", () => ({
  api: { listPlugins: async () => ["prometheus", "zipkin", "opentelemetry", "skywalking-logger"] },
}))

describe("gateway compatibility", () => {
  const engine = readFileSync(resolve(__dirname, "../../../gateway/src/plugins/mod.rs"), "utf8")
  const ignored = engine.match(/pub const OBSERVABILITY_ONLY[^=]+=\s*&\[([^\]]+)\]/)?.[1].match(/[a-z0-9-]+/g)
  it("offline picker excludes configurations ignored by the data plane", () => {
    expect(ignored).toContain("zipkin")
    expect(getDefaultPlugins().filter(p => ignored?.includes(p.name)).map(p => p.name)).toEqual([])
  })
  it("online picker excludes plugins accepted only for compatibility", async () => {
    expect((await fetchAllPlugins()).map(p => p.name).sort()).toEqual(["opentelemetry", "skywalking-logger"])
  })
  it("matches the data plane's boolean _meta.disable", () => {
    const withMeta = (disable: unknown) => ({ name: "aws-lambda", enabled: true, config: { _meta: { disable } } })
    expect(unsupportedPolicyWarning([withMeta("true")])).toContain("aws-lambda")
    expect(unsupportedPolicyWarning([withMeta(true)])).toBeNull()
  })
})
