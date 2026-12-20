import { describe, it, expect } from "vitest"
import { PLUGIN_FORM_REGISTRY, type PluginFieldDef } from "@/lib/plugin-forms"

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
