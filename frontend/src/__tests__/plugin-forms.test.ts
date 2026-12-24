// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect } from "vitest"
import { PLUGIN_FORM_REGISTRY, credentialForm, addArrayItem, jsonFieldText, parseJsonField, type PluginFieldDef } from "@/lib/plugin-forms"
import { jsonSchemaToFormDef } from "@/components/flow/schema-to-form"

function fieldsOf(plugin: string): PluginFieldDef[] {
  const def = PLUGIN_FORM_REGISTRY[plugin]
  expect(def, `form for ${plugin}`).toBeDefined()
  return def.groups.flatMap((g) => g.fields)
}

function field(plugin: string, key: string): PluginFieldDef | undefined {
  return fieldsOf(plugin).find((f) => f.key === key)
}

describe("plugin forms — API Gateway 3.21 schemas", () => {
  // cas-auth requires cookie.secret (minLength 32) since 3.17
  it("cas-auth asks for a required cookie secret", () => {
    const secret = field("cas-auth", "cookie.secret")
    expect(secret).toBeDefined()
    expect(secret?.required).toBe(true)
    expect(secret?.type).toBe("password")
  })

  it("cas-auth exposes cookie secure and samesite options", () => {
    expect(field("cas-auth", "cookie.secure")?.type).toBe("boolean")
    const samesite = field("cas-auth", "cookie.samesite")
    expect(samesite?.type).toBe("enum")
    expect(samesite?.options?.map((o) => o.value)).toEqual(["Lax", "None"])
  })

  // Since 3.20 the wolf-rbac Route/Service schema only has header_prefix;
  // server/appid live on the Consumer.
  it("wolf-rbac route form only configures header_prefix", () => {
    const keys = fieldsOf("wolf-rbac").map((f) => f.key)
    expect(keys).toEqual(["header_prefix"])
  })
})

describe("external auth forms", () => {
  it("authz-keycloak takes a token endpoint or a discovery URL, only the UMA grant", () => {
    expect(field("authz-keycloak", "token_endpoint")?.required).toBeFalsy()
    expect(field("authz-keycloak", "grant_type")).toBeUndefined()
    for (const key of ["access_denied_redirect_uri", "password_grant_token_generation_incoming_uri", "timeout", "ssl_verify"]) {
      expect(field("authz-keycloak", key), key).toBeDefined()
    }
    for (const group of PLUGIN_FORM_REGISTRY["authz-keycloak"].groups) {
      expect(group.fields.length, group.title).toBeGreaterThan(0)
    }
  })

  it("ldap-auth can hide credentials and opa can send headers upstream", () => {
    expect(field("ldap-auth", "hide_credentials")?.type).toBe("boolean")
    expect(field("opa", "send_headers_upstream")?.type).toBe("string-array")
  })

  it("oidc-jwt offers the providers and their checks", () => {
    const provider = field("oidc-jwt", "provider")
    expect(provider?.options?.map((o) => o.value)).toEqual(["keycloak", "okta", "auth0", "entra", "generic"])
    for (const key of ["issuer", "audience", "required_roles", "required_scopes", "client_id_claim", "allowed_tenants", "propagate_auth_header"]) {
      expect(field("oidc-jwt", key), key).toBeDefined()
    }
    expect(field("oidc-jwt", "allowed_tenants")?.visibleWhen).toEqual({ field: "provider", value: "entra" })
  })
})

describe("application credentials", () => {
  it("oidc-jwt and ldap-auth credentials name the client and the DN", () => {
    expect(credentialForm("oidc-jwt")?.groups.flatMap((g) => g.fields).map((f) => f.key)).toEqual(["client_id"])
    expect(credentialForm("ldap-auth")?.groups.flatMap((g) => g.fields).map((f) => f.key)).toEqual(["user_dn"])
    expect(credentialForm("basic-auth")).toBe(PLUGIN_FORM_REGISTRY["basic-auth"])
  })
})

describe("limit-count form", () => {
  const keys = () => fieldsOf("limit-count").map((f) => f.key)

  it("offers every key type, window type and policy", () => {
    expect(field("limit-count", "key_type")?.options?.map((o) => o.value)).toEqual([
      "var", "var_combination", "constant",
    ])
    expect(field("limit-count", "window_type")?.options?.map((o) => o.value)).toEqual([
      "fixed", "sliding",
    ])
    expect(field("limit-count", "policy")?.options?.map((o) => o.value)).toEqual([
      "local", "redis", "redis-cluster", "redis-sentinel",
    ])
    expect(field("limit-count", "allow_degradation")?.type).toBe("boolean")
  })

  // redis_sentinels is a list of {host, port}: set in the JSON tab
  it("configures Redis Sentinel", () => {
    expect(keys()).toEqual(expect.arrayContaining([
      "redis_master_name", "redis_role", "sentinel_password",
    ]))
    const group = PLUGIN_FORM_REGISTRY["limit-count"].groups.find((g) =>
      g.fields.some((f) => f.key === "redis_master_name"))
    expect(group?.visibleWhen).toEqual({ field: "policy", value: "redis-sentinel" })
    expect(group?.description).toContain("redis_sentinels")
  })

  // the schema has no redis_cluster_password: the cluster's is redis_password
  it("redis-cluster forms send the password the schema knows", () => {
    for (const plugin of ["limit-count", "limit-req", "limit-conn"]) {
      expect(fieldsOf(plugin).map((f) => f.key)).not.toContain("redis_cluster_password")
    }
    const cluster = PLUGIN_FORM_REGISTRY["limit-count"].groups.find((g) =>
      g.visibleWhen?.value === "redis-cluster")
    expect(cluster?.fields.map((f) => f.key)).toContain("redis_password")
  })

  it("Redis takes a username and TLS", () => {
    expect(keys()).toEqual(expect.arrayContaining(["redis_username", "redis_ssl", "redis_ssl_verify"]))
  })
})

describe("AI gateway forms", () => {
  const keys = (plugin: string) => fieldsOf(plugin).map((f) => f.key)

  it("ai-proxy reaches any endpoint and caps what it reads and streams", () => {
    expect(field("ai-proxy", "provider")?.options?.map((o) => o.value)).toEqual(expect.arrayContaining([
      "openai", "openai-compatible", "deepseek", "openrouter", "aimlapi", "azure-openai", "anthropic",
    ]))
    // Azure and self-hosted models need it: shown for every provider
    expect(field("ai-proxy", "override.endpoint")?.visibleWhen).toBeUndefined()
    expect(keys("ai-proxy")).toEqual(expect.arrayContaining([
      "auth.header.x-api-key", "override.llm_options.max_tokens", "max_req_body_size",
      "max_stream_duration_ms", "max_response_bytes",
    ]))
  })

  it("ai-proxy reaches Gemini, Vertex AI and Bedrock with their own credentials", () => {
    expect(field("ai-proxy", "provider")?.options?.map((o) => o.value)).toEqual(expect.arrayContaining([
      "gemini", "vertex-ai", "bedrock",
    ]))
    for (const key of ["auth.aws.access_key_id", "auth.aws.secret_access_key", "auth.aws.session_token"]) {
      expect(field("ai-proxy", key)?.type).toBe("password")
    }
    // the region is the only provider_conf field Bedrock reads
    const bedrock = PLUGIN_FORM_REGISTRY["ai-proxy"].groups.find((g) => g.title === "Bedrock")
    expect(bedrock?.visibleWhen).toEqual({ field: "provider", value: "bedrock" })
    expect(bedrock?.fields.map((f) => f.key)).toContain("provider_conf.region")
    // a token lifetime cap for the Vertex AI service account
    expect(keys("ai-proxy")).toContain("auth.gcp.max_ttl")
  })

  // a text field would save the instances as a string
  it("ai-proxy-multi sets its instances in the JSON tab and tunes fallback", () => {
    expect(keys("ai-proxy-multi")).not.toContain("instances")
    const described = PLUGIN_FORM_REGISTRY["ai-proxy-multi"].groups.some((g) =>
      g.description?.includes("instances"))
    expect(described).toBe(true)
    expect(keys("ai-proxy-multi")).toEqual(expect.arrayContaining([
      "max_retries", "retry_on_failure_within_ms", "balancer.hash_on", "balancer.key",
    ]))
    expect(field("ai-proxy-multi", "balancer.key")?.visibleWhen).toEqual({ field: "balancer.algorithm", value: "chash" })
  })

  it("ai-proxy-multi offers the semantic balancer and instance health checks", () => {
    expect(field("ai-proxy-multi", "balancer.algorithm")?.options?.map((o) => o.value)).toContain("semantic")
    const text = PLUGIN_FORM_REGISTRY["ai-proxy-multi"].groups.map((g) => g.description ?? "").join(" ")
    expect(text).toContain("semantic_opts")
    expect(text).toContain("checks")
    expect(text).not.toMatch(/apisix/i)
  })

  it("ai-rate-limiting charges by expression and counts in Redis", () => {
    expect(field("ai-rate-limiting", "limit_strategy")?.options?.map((o) => o.value)).toContain("expression")
    expect(field("ai-rate-limiting", "cost_expr")?.visibleWhen).toEqual({ field: "limit_strategy", value: "expression" })
    // instances or rules (JSON tab) replace the route-wide limit
    expect(field("ai-rate-limiting", "limit")?.required).toBeFalsy()
    expect(field("ai-rate-limiting", "policy")?.options?.map((o) => o.value)).toEqual([
      "local", "redis", "redis-cluster", "redis-sentinel",
    ])
    expect(keys("ai-rate-limiting")).toEqual(expect.arrayContaining(["redis_host", "allow_degradation"]))
  })

  it("the guards check prompts and answers, streams included", () => {
    expect(field("ai-lakera-guard", "api_key")?.type).toBe("password")
    expect(field("ai-lakera-guard", "direction")?.options?.map((o) => o.value)).toEqual(["input", "output", "both"])
    expect(field("ai-lakera-guard", "action")?.options?.map((o) => o.value)).toEqual(["block", "alert"])
    expect(keys("ai-lakera-guard")).toEqual(expect.arrayContaining(["project_id", "fail_open", "deny_code"]))
    for (const plugin of ["ai-aws-content-moderation", "ai-aliyun-content-moderation"]) {
      expect(keys(plugin)).toEqual(expect.arrayContaining(["check_request", "check_response", "deny_code", "deny_message"]))
      expect(field(plugin, "stream_check_mode")?.options?.map((o) => o.value)).toEqual(["final_packet", "realtime"])
      expect(field(plugin, "request_check_mode")?.options?.map((o) => o.value)).toEqual(["last", "all"])
    }
    expect(field("ai-aliyun-content-moderation", "access_key_secret")?.type).toBe("password")
    expect(field("ai-aliyun-content-moderation", "risk_level_bar")?.options?.map((o) => o.value)).toEqual([
      "none", "low", "medium", "high", "max",
    ])
    const text = ["ai-lakera-guard", "ai-aws-content-moderation", "ai-aliyun-content-moderation"]
      .flatMap((p) => fieldsOf(p).map((f) => `${f.label} ${f.description ?? ""}`)).join(" ")
    expect(text).not.toMatch(/apisix/i)
  })

  it("ai-cache keeps answers in Redis, exact and by meaning", () => {
    expect(field("ai-cache", "redis_host")?.required).toBe(true)
    expect(field("ai-cache", "redis_password")?.type).toBe("password")
    expect(keys("ai-cache")).toEqual(expect.arrayContaining([
      "exact.ttl", "max_cache_body_size", "cache_headers", "cache_key.share_across_routes", "cache_key.include_consumer",
    ]))
    const semantic = PLUGIN_FORM_REGISTRY["ai-cache"].groups.find((g) => g.title.includes("Semantic"))
    expect(semantic?.fields.map((f) => f.key)).toEqual(expect.arrayContaining([
      "semantic.similarity_threshold", "semantic.embedding.openai.model", "semantic.embedding.openai.api_key",
    ]))
    expect(field("ai-cache", "semantic.embedding.openai.api_key")?.type).toBe("password")
    const text = PLUGIN_FORM_REGISTRY["ai-cache"].groups.map((g) => g.description ?? "").join(" ")
    expect(text).toContain("layers")
    expect(text).not.toMatch(/apisix/i)
  })

  it("proxy-cache sends lists and numbers the gateway accepts", () => {
    expect(field("proxy-cache", "cache_key")?.type).toBe("string-array")
    expect(field("proxy-cache", "cache_key")?.defaultValue).toEqual(["$host", "$request_uri"])
    expect(field("proxy-cache", "cache_bypass")?.type).toBe("string-array")
    expect(field("proxy-cache", "no_cache")?.type).toBe("string-array")
    expect(field("proxy-cache", "cache_http_status")?.type).toBe("integer-array")
    expect(field("proxy-cache", "cache_method")?.defaultValue).toEqual(["GET", "HEAD"])
    expect(keys("proxy-cache")).toEqual(expect.arrayContaining([
      "cache_control", "consumer_isolation", "cache_set_cookie", "max_resp_body_size", "cache_ttl",
    ]))
    const text = PLUGIN_FORM_REGISTRY["proxy-cache"].groups.flatMap((g) =>
      [g.description ?? "", ...g.fields.map((f) => f.description ?? "")]).join(" ")
    expect(text).not.toMatch(/apisix|nginx variable/i)
  })

  it("graphql-proxy-cache caches queries in a zone of its strategy", () => {
    expect(field("graphql-proxy-cache", "cache_strategy")?.options?.map((o) => o.value)).toEqual(["disk", "memory"])
    expect(field("graphql-proxy-cache", "cache_zone")?.defaultValue).toBe("disk_cache_one")
    expect(field("graphql-proxy-cache", "cache_ttl")?.defaultValue).toBe(300)
    expect(keys("graphql-proxy-cache")).toEqual(expect.arrayContaining(["consumer_isolation", "cache_set_cookie"]))
    const text = PLUGIN_FORM_REGISTRY["graphql-proxy-cache"].groups.flatMap((g) =>
      [g.description ?? "", ...g.fields.map((f) => f.description ?? "")]).join(" ")
    expect(text).toContain("mutation")
    expect(text).not.toMatch(/apisix/i)
  })

  it("public-api has a form", () => {
    expect(field("public-api", "uri")?.type).toBe("string")
  })

  it("integer lists keep numbers and refuse the rest", () => {
    expect(addArrayItem([200], "404", true)).toEqual([200, 404])
    expect(addArrayItem([200], "200", true)).toEqual([200])
    expect(addArrayItem([200], "abc", true)).toEqual([200])
    expect(addArrayItem(["a"], " b ", false)).toEqual(["a", "b"])
    expect(addArrayItem(["a"], "", false)).toEqual(["a"])
  })

  it("prompt guard, decorator and template have forms", () => {
    expect(field("ai-prompt-guard", "fail_mode")?.options?.map((o) => o.value)).toEqual(["skip", "warn", "error"])
    expect(PLUGIN_FORM_REGISTRY["ai-prompt-decorator"]).toBeDefined()
    expect(PLUGIN_FORM_REGISTRY["ai-prompt-template"]).toBeDefined()
    const template = PLUGIN_FORM_REGISTRY["ai-prompt-template"].groups.map((g) => g.description ?? "").join(" ")
    expect(template).toContain("templates")
  })
})

describe("grpc-web form", () => {
  it("covers the request size limit and the CORS headers", () => {
    const fields = PLUGIN_FORM_REGISTRY["grpc-web"].groups.flatMap((g) => g.fields)
    const size = fields.find((f) => f.key === "max_req_body_size")
    expect(size?.type).toBe("integer")
    expect(size?.defaultValue).toBe(67108864)
    expect(fields.find((f) => f.key === "cors_allow_headers")?.defaultValue).toBe("content-type,x-grpc-web,x-user-agent")
  })
})

describe("JSON fields", () => {
  it("are kept as JSON values, not as their text", () => {
    for (const [plugin, def] of Object.entries(PLUGIN_FORM_REGISTRY)) {
      for (const f of def.groups.flatMap((g) => g.fields)) {
        if (/\(JSON/.test(f.label)) expect(f.type, `${plugin}.${f.key}`).toBe("json")
      }
    }
  })

  it("parse what is typed: empty is unset, invalid JSON an error", () => {
    expect(parseJsonField("")).toEqual({ value: undefined })
    expect(parseJsonField("  ")).toEqual({ value: undefined })
    expect(parseJsonField('[{"name": "a", "source": "$.a"}]')).toEqual({ value: [{ name: "a", source: "$.a" }] })
    expect(parseJsonField("[1,")).toHaveProperty("error")
  })

  it("show a stored value as its JSON", () => {
    expect(jsonFieldText(undefined)).toBe("")
    expect(jsonFieldText([{ id: 1 }])).toBe('[\n  {\n    "id": 1\n  }\n]')
    // a value saved as text by older forms is shown as it is
    expect(jsonFieldText('[{"id": 1}]')).toBe('[{"id": 1}]')
  })

  it("come from object and complex array schemas", () => {
    const def = jsonSchemaToFormDef("x", {
      type: "object",
      properties: {
        headers: { type: "object" },
        rules: { type: "array", items: { type: "object" } },
        tags: { type: "array", items: { type: "string" } },
      },
    })
    const types = Object.fromEntries((def?.groups ?? []).flatMap((g) => g.fields).map((f) => [f.key, f.type]))
    expect(types).toMatchObject({ headers: "json", rules: "json", tags: "string-array" })
  })
})

describe("http-callout form", () => {
  it("has the callout's new settings, typed as the gateway reads them", () => {
    expect(field("http-callout", "exit_on_status")?.type).toBe("integer-array")
    expect(field("http-callout", "extract")?.type).toBe("json")
    expect(field("http-callout", "variables")?.type).toBe("json")
    expect(field("http-callout", "error_condition")?.type).toBe("json")
    expect(field("http-callout", "ignore_timeouts")?.type).toBe("boolean")
    expect(field("http-callout", "body")?.type).toBe("text")
  })

  it("runs on the request, the response or after it", () => {
    const phase = field("http-callout", "phase")
    expect(phase?.type).toBe("enum")
    expect(phase?.options?.map((o) => o.value)).toEqual(["request", "response", "log"])
    expect(field("http-callout", "max_body_size")?.type).toBe("integer")
    // after the response there is nothing to refuse nor to set
    const groups = PLUGIN_FORM_REGISTRY["http-callout"].groups
    for (const title of ["Response Extraction", "Error Handling"]) {
      expect(groups.find((g) => g.title === title)?.visibleWhen, title).toEqual({ field: "phase", notValue: "log" })
    }
  })
})
