// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The console offers only the plugins the gateway runs (issue #117), and
// points out the policies a flow already holds that the gateway would refuse.

import { readFileSync } from "node:fs"
import { resolve } from "node:path"
import { describe, expect, it, vi } from "vitest"

let listPlugins: () => Promise<unknown> = async () => []
vi.mock("@/lib/api-client", () => ({ api: { listPlugins: () => listPlugins() } }))

import { AUTH_PLUGINS, GLOBAL_POLICY_EXCLUDED_PLUGINS, PLUGINS } from "@/lib/constants"
import { UNSUPPORTED_PLUGINS, isUnsupportedPlugin, unsupportedPolicyWarning } from "@/lib/unsupported-plugins"

// FuseoneGatewayPlugins in the backend: the list the gateway runs.
function gatewayPlugins(): string[] {
  const src = readFileSync(resolve(__dirname, "../../../backend/internal/service/gateway_store_admin.go"), "utf8")
  const block = src.slice(src.indexOf("var FuseoneGatewayPlugins = []string{"))
  return [...block.slice(0, block.indexOf("}")).matchAll(/"([a-z0-9-]+)"/g)].map((m) => m[1])
}

async function freshRegistry() {
  vi.resetModules()
  return import("@/lib/plugin-registry")
}

describe("supported plugins", () => {
  it("every plugin the console offers runs on the gateway", () => {
    const gateway = new Set(gatewayPlugins())
    expect(gateway.size).toBeGreaterThan(70)
    expect(PLUGINS.map((p) => p.name).filter((n) => !gateway.has(n))).toEqual([])
    expect([...AUTH_PLUGINS, ...GLOBAL_POLICY_EXCLUDED_PLUGINS].filter((n) => !gateway.has(n))).toEqual([])
  })

  it("the unsupported list holds no plugin the gateway runs", () => {
    const gateway = new Set(gatewayPlugins())
    expect(UNSUPPORTED_PLUGINS.filter((n) => gateway.has(n))).toEqual([])
    expect(isUnsupportedPlugin("serverless-pre-function")).toBe(true)
    expect(isUnsupportedPlugin("key-auth")).toBe(false)
  })

  it("the gallery lists what the gateway reports, nothing more", async () => {
    listPlugins = async () => ["key-auth", "script"]
    const { fetchAllPlugins } = await freshRegistry()
    const names = (await fetchAllPlugins()).map((p) => p.name).sort()
    expect(names).toEqual(["key-auth", "script"])
  })

  it("the gallery drops an unsupported name even if a gateway reports it", async () => {
    listPlugins = async () => ["key-auth", "aws-lambda"]
    const { fetchAllPlugins } = await freshRegistry()
    expect((await fetchAllPlugins()).map((p) => p.name)).toEqual(["key-auth"])
  })

  it("the offline fallback offers no unsupported plugin", async () => {
    listPlugins = async () => {
      throw new Error("offline")
    }
    const { fetchAllPlugins } = await freshRegistry()
    const names = (await fetchAllPlugins()).map((p) => p.name)
    expect(names.length).toBeGreaterThan(70)
    expect(names.filter(isUnsupportedPlugin)).toEqual([])
  })
})

describe("unsupported policies already in a flow", () => {
  const policy = (name: string, enabled = true) => ({ name, enabled })

  it("names the enabled ones and says deploy is refused", () => {
    const warning = unsupportedPolicyWarning([policy("key-auth"), policy("serverless-pre-function"), policy("datadog")])
    expect(warning).toContain("serverless-pre-function")
    expect(warning).toContain("datadog")
    expect(warning).not.toContain("key-auth")
    expect(warning).toMatch(/deploy/i)
    expect(warning).not.toMatch(/apisix/i)
  })

  it("ignores disabled ones", () => {
    expect(unsupportedPolicyWarning([policy("datadog", false), policy("key-auth")])).toBeNull()
  })

  it("says nothing for a supported flow", () => {
    expect(unsupportedPolicyWarning([])).toBeNull()
  })
})
