// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { getPluginDef } from "@/lib/constants"
import { PLUGIN_FORM_REGISTRY, type PluginFieldDef } from "@/lib/plugin-forms"
import { PLUGIN_DOCS } from "@/lib/plugin-docs"

const GATEWAY_ONLY = ["script", "client-cert", "hmac-signature", "client-ip-allowlist", "geoip-restriction"]

function fields(plugin: string): PluginFieldDef[] {
  return PLUGIN_FORM_REGISTRY[plugin].groups.flatMap((g) => g.fields)
}

function field(plugin: string, key: string): PluginFieldDef {
  const f = fields(plugin).find((x) => x.key === key)
  expect(f, `${plugin}.${key}`).toBeDefined()
  return f as PluginFieldDef
}

describe("plugins only the FuseOne Gateway has", () => {
  it.each(GATEWAY_ONLY)("%s is offered, marked, with a form and its docs", (name) => {
    const def = getPluginDef(name)
    expect(def?.gatewayOnly).toBe(true)
    expect(PLUGIN_FORM_REGISTRY[name]?.pluginName).toBe(name)
    const doc = PLUGIN_DOCS[name]
    expect(doc.overview).toMatch(/FuseOne Gateway only/)
    expect(doc.useCases.length).toBeGreaterThanOrEqual(3)
    expect(doc.examples.length).toBeGreaterThanOrEqual(2)
    const text = JSON.stringify([def, PLUGIN_FORM_REGISTRY[name], doc])
    expect(text).not.toMatch(/apisix/i)
    expect(text).not.toMatch(/\bcora\b/i)
    for (const g of PLUGIN_FORM_REGISTRY[name].groups) {
      expect(g.fields.length, g.title).toBeGreaterThan(0)
    }
  })

  it("script takes its source and its limits", () => {
    expect(field("script", "source")).toMatchObject({ type: "text", required: true })
    expect(field("script", "timeout_ms")).toMatchObject({ defaultValue: 10, min: 1, max: 1000 })
    expect(field("script", "memory_limit_mb")).toMatchObject({ defaultValue: 16, min: 1, max: 256 })
    expect(field("script", "on_error").options?.map((o) => o.value)).toEqual(["fail", "continue"])
  })

  it("client-cert shows the header settings only for a proxy's header", () => {
    expect(field("client-cert", "source").options?.map((o) => o.value)).toEqual(["tls", "header", "body"])
    expect(field("client-cert", "header").visibleWhen).toEqual({ field: "source", value: "header" })
    expect(field("client-cert", "trusted_addresses").visibleWhen).toEqual({ field: "source", value: "header" })
    expect(field("client-cert", "body_field").visibleWhen).toEqual({ field: "source", value: "body" })
    // revocation and token binding stay off until asked for
    expect(field("client-cert", "revocation.mode").defaultValue).toBeUndefined()
    expect(field("client-cert", "token_binding.header").defaultValue).toBeUndefined()
    expect(field("client-cert", "revocation.on_unavailable").options?.map((o) => o.value)).toEqual(["fail", "pass"])
  })

  it("hmac-signature offers the senders' schemes, and plain's settings only for plain", () => {
    expect(field("hmac-signature", "scheme").options?.map((o) => o.value)).toEqual(["plain", "github", "stripe", "slack", "shopify"])
    expect(field("hmac-signature", "secrets").type).toBe("string-array")
    for (const key of ["algorithm", "encoding", "prefix"]) {
      expect(field("hmac-signature", key).visibleWhen, key).toEqual({ field: "scheme", value: "plain" })
    }
    expect(field("hmac-signature", "algorithm").options?.map((o) => o.value)).toEqual(["sha1", "sha256", "sha384", "sha512"])
  })

  it("client-ip-allowlist reads the client where its source says", () => {
    expect(field("client-ip-allowlist", "client_id_source").options?.map((o) => o.value)).toEqual(["oauth", "consumer", "var", "token_request"])
    expect(field("client-ip-allowlist", "client_id_var").visibleWhen).toEqual({ field: "client_id_source", value: "var" })
    expect(field("client-ip-allowlist", "max_body_size").visibleWhen).toEqual({ field: "client_id_source", value: "token_request" })
    expect(field("client-ip-allowlist", "rules")).toMatchObject({ type: "json", required: true })
    expect(field("client-ip-allowlist", "unknown_client_action").options?.map((o) => o.value)).toEqual(["deny", "allow"])
  })

  it("geoip-restriction takes allow and deny rules", () => {
    expect(field("geoip-restriction", "allow").type).toBe("json")
    expect(field("geoip-restriction", "deny").type).toBe("json")
    expect(field("geoip-restriction", "fail_on_unknown")).toMatchObject({ type: "boolean", defaultValue: true })
  })
})

describe("gateway form edits", () => {
  it("uses the effective scheme for display and removes only plain fields on preset selection", () => {
    const form = PLUGIN_FORM_REGISTRY["hmac-signature"]
    expect(form.displayConfig?.({})).toEqual({ scheme: "plain" })
    const edited = { scheme: "github", algorithm: "sha256", encoding: "hex", prefix: "p", header: "x-custom" }
    expect(form.afterEdit?.(edited, "scheme")).toEqual({ scheme: "github", header: "x-custom" })
  })

  it("removes obsolete client source settings while preserving the rules", () => {
    const form = PLUGIN_FORM_REGISTRY["client-ip-allowlist"]
    const rules = [{ client_id: "app", ips: "10.0.0.1" }]
    for (const old of [{ client_id_var: "route_id" }, { max_body_size: 1024 }]) {
      const next = { ...old, client_id_source: "consumer", rules }
      expect(form.afterEdit?.(next, "client_id_source")).toEqual({ client_id_source: "consumer", rules })
    }
  })

  it("shows the gateway's implicit CRL mode and removes the whole group on an explicit Off", () => {
    const form = PLUGIN_FORM_REGISTRY["client-cert"]
    const config = { revocation: { cache_ttl: 60 } }
    expect(form.displayConfig?.({})).toEqual({})
    expect(form.displayConfig?.(config)).toEqual({ revocation: { mode: "crl", cache_ttl: 60 } })
    expect(form.afterEdit?.(config, "revocation.mode")).toEqual({})
  })
})
