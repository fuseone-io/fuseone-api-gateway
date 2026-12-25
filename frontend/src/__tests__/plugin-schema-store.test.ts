// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, vi, beforeEach } from "vitest"

const getPluginSchema = vi.fn()
vi.mock("@/lib/api-client", () => ({ api: { getPluginSchema: (n: string) => getPluginSchema(n) } }))

import { usePluginSchemaStore, schemaKey } from "@/stores/plugin-schema-store"
import { useEnvironmentStore } from "@/stores/environment-store"
import type { Environment } from "@/types/environment"

const env = (id: string, engine: Environment["engine"]) => ({ id, engine }) as Environment

function on(id: string, engine: Environment["engine"]) {
  useEnvironmentStore.setState({
    environments: [env("a", "apisix"), env("b", "fuseone-gw"), env("c", "fuseone-gw")],
    activeEnvironmentId: id,
  })
  expect(useEnvironmentStore.getState().activeEnvironment()?.engine).toBe(engine)
}

const schema = (field: string) => ({ type: "object", properties: { [field]: { type: "string" } } })

describe("plugin schema cache", () => {
  beforeEach(() => {
    getPluginSchema.mockReset()
    usePluginSchemaStore.setState({ forms: {} })
  })

  it("keys a schema by environment, engine and plugin", () => {
    on("a", "apisix")
    expect(schemaKey("cors")).toBe("a|apisix|cors")
    on("b", "fuseone-gw")
    expect(schemaKey("cors")).toBe("b|fuseone-gw|cors")
  })

  it("asks again in another environment, and not twice in one", async () => {
    getPluginSchema.mockResolvedValueOnce(schema("from_apisix")).mockResolvedValueOnce(schema("from_gw"))
    on("a", "apisix")
    await usePluginSchemaStore.getState().load("cors")
    await usePluginSchemaStore.getState().load("cors")
    on("b", "fuseone-gw")
    await usePluginSchemaStore.getState().load("cors")
    expect(getPluginSchema).toHaveBeenCalledTimes(2)

    const { forms } = usePluginSchemaStore.getState()
    const keys = (k: string) => forms[k]?.groups.flatMap((g) => g.fields.map((f) => f.key))
    expect(keys("a|apisix|cors")).toEqual(["from_apisix"])
    expect(keys("b|fuseone-gw|cors")).toEqual(["from_gw"])
  })

  it("keeps a failed read as no form, for that environment only", async () => {
    getPluginSchema.mockRejectedValueOnce(new Error("404")).mockResolvedValueOnce(schema("x"))
    on("b", "fuseone-gw")
    await usePluginSchemaStore.getState().load("script")
    expect(usePluginSchemaStore.getState().forms["b|fuseone-gw|script"]).toBeNull()
    on("c", "fuseone-gw")
    await usePluginSchemaStore.getState().load("script")
    expect(usePluginSchemaStore.getState().forms["c|fuseone-gw|script"]).not.toBeNull()
  })
})
