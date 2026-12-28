// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { readFileSync } from "node:fs"
import { resolve } from "node:path"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"

interface Schema {
  type?: string | string[]
  minimum?: number
  maximum?: number
  default?: unknown
  properties?: Record<string, Schema>
  additionalProperties?: boolean | Schema
}

// The gateway's plugin schemas, as its build derives them.
const artifact = JSON.parse(
  readFileSync(resolve(__dirname, "../../../gateway/schemas/plugins.json"), "utf8"),
) as { format: number; plugins: Record<string, Schema> }

// Form fields the gateway's schemas do not list, and why. Kept exact: a
// new mismatch, or one that went away, fails the test.
const KNOWN: Record<string, string[]> = {
  // the consumer's credential: the artifact has the route's schema only
  credential: [
    "basic-auth: password", "basic-auth: username",
    "hmac-auth: access_key", "hmac-auth: algorithm", "hmac-auth: encode_uri_params",
    "hmac-auth: keep_headers", "hmac-auth: secret_key",
    "jwt-auth: algorithm", "jwt-auth: base64_secret", "jwt-auth: exp", "jwt-auth: key",
    "jwt-auth: lifetime_grace_period", "jwt-auth: private_key", "jwt-auth: public_key", "jwt-auth: secret",
    "key-auth: key",
  ],
  // APISIX's, which the gateway does not read (local policy only, bearer
  // tokens only, no upstream keepalive setting)
  apisixOnly: [
    "ai-request-rewrite: keepalive",
    "limit-conn: only_use_default_delay",
    ...["limit-conn", "limit-req"].flatMap((p) =>
      ["redis_cluster_name", "redis_cluster_nodes", "redis_database", "redis_host", "redis_password",
        "redis_password", "redis_port", "redis_ssl", "redis_ssl_verify", "redis_timeout", "redis_username"]
        .map((f) => `${p}: ${f}`)),
    "openid-connect: logout_path", "openid-connect: post_logout_redirect_uri", "openid-connect: redirect_uri",
    "openid-connect: scope", "openid-connect: set_id_token_header", "openid-connect: token_endpoint_auth_method",
  ],
  // neither gateway reads it: SASL is brokers[].sasl_config (to fix in the form)
  wrong: ["kafka-logger: producer_sasl.mechanism", "kafka-logger: producer_sasl.password", "kafka-logger: producer_sasl.user"],
}

function mismatches(): string[] {
  const out: string[] = []
  for (const [plugin, form] of Object.entries(PLUGIN_FORM_REGISTRY)) {
    const schema = artifact.plugins[plugin]
    if (!schema?.properties) continue
    for (const field of form.groups.flatMap((g) => g.fields)) {
      const top = field.key.split(".")[0]
      // _-prefixed keys are the form's own (a whitelist/blacklist switch)
      if (!top.startsWith("_") && !(top in schema.properties)) out.push(`${plugin}: ${field.key}`)
    }
  }
  return out.sort()
}

describe("plugin forms and the gateway's schemas", () => {
  it("is the artifact's first format, with every plugin an object", () => {
    expect(artifact.format).toBe(1)
    for (const [name, schema] of Object.entries(artifact.plugins)) {
      expect(schema.type, name).toBe("object")
    }
  })

  it("forms ask for the fields the gateway reads, but for the known ones", () => {
    expect(mismatches()).toEqual(Object.values(KNOWN).flat().sort())
  })

  it("asks for the response document limits within the gateway's bounds", () => {
    for (const plugin of ["data-masking", "xml-json"]) {
      const field = PLUGIN_FORM_REGISTRY[plugin].groups.flatMap((g) => g.fields).find((f) => f.key === "max_body_size")
      const schema = artifact.plugins[plugin].properties?.max_body_size
      expect(field, plugin).toBeDefined()
      expect(
        { type: field?.type, min: field?.min, max: field?.max, defaultValue: field?.defaultValue },
        plugin,
      ).toEqual({ type: "integer", min: schema?.minimum, max: schema?.maximum, defaultValue: schema?.default })
    }
  })
})
