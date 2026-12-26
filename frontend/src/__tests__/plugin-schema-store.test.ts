// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, vi, beforeEach } from "vitest"

const getPluginSchema = vi.fn()
vi.mock("@/lib/api-client", async (orig) => ({
  ...(await orig<typeof import("@/lib/api-client")>()),
  api: { getPluginSchema: (n: string) => getPluginSchema(n) },
}))

import { ApiError } from "@/lib/api-client"
import { usePluginSchemaStore, schemaKey } from "@/stores/plugin-schema-store"
import { useEnvironmentStore } from "@/stores/environment-store"
import type { Environment } from "@/types/environment"

const env = (id: string) => ({ id, engine: "fuseone-gw" }) as Environment

function on(id: string) {
  useEnvironmentStore.setState({ environments: [env("a"), env("b"), env("c")], activeEnvironmentId: id })
  expect(useEnvironmentStore.getState().activeEnvironment()?.id).toBe(id)
}

const schema = (field: string) => ({ type: "object", properties: { [field]: { type: "string" } } })

describe("plugin schema cache", () => {
  beforeEach(() => {
    getPluginSchema.mockReset()
    usePluginSchemaStore.setState({ forms: {} })
  })

  it("keys a schema by environment and plugin", () => {
    on("a")
    expect(schemaKey("cors")).toBe("a|cors")
    on("b")
    expect(schemaKey("cors")).toBe("b|cors")
  })

  it("asks again in another environment, and not twice in one", async () => {
    getPluginSchema.mockResolvedValueOnce(schema("from_a")).mockResolvedValueOnce(schema("from_gw"))
    on("a")
    await usePluginSchemaStore.getState().load("cors")
    await usePluginSchemaStore.getState().load("cors")
    on("b")
    await usePluginSchemaStore.getState().load("cors")
    expect(getPluginSchema).toHaveBeenCalledTimes(2)

    const { forms } = usePluginSchemaStore.getState()
    const keys = (k: string) => forms[k]?.groups.flatMap((g) => g.fields.map((f) => f.key))
    expect(keys("a|cors")).toEqual(["from_a"])
    expect(keys("b|cors")).toEqual(["from_gw"])
  })

  it("keeps a plugin without a schema (404) as no form, for that environment only", async () => {
    getPluginSchema.mockRejectedValueOnce(new ApiError("no schema", 404)).mockResolvedValueOnce(schema("x"))
    on("b")
    await usePluginSchemaStore.getState().load("script")
    await usePluginSchemaStore.getState().load("script")
    expect(usePluginSchemaStore.getState().forms["b|script"]).toBeNull()
    on("c")
    await usePluginSchemaStore.getState().load("script")
    expect(usePluginSchemaStore.getState().forms["c|script"]).not.toBeNull()
    expect(getPluginSchema).toHaveBeenCalledTimes(2)
  })

  it("asks again after a read was cancelled or failed (A, B, back to A)", async () => {
    getPluginSchema
      .mockRejectedValueOnce(new DOMException("aborted", "AbortError"))
      .mockResolvedValueOnce(schema("from_b"))
      .mockRejectedValueOnce(new ApiError("bad gateway", 502))
      .mockResolvedValueOnce(schema("from_a"))
    on("a")
    await usePluginSchemaStore.getState().load("cors")
    on("b")
    await usePluginSchemaStore.getState().load("cors")
    on("a")
    await usePluginSchemaStore.getState().load("cors")
    expect("a|cors" in usePluginSchemaStore.getState().forms).toBe(false)
    await usePluginSchemaStore.getState().load("cors")
    const form = usePluginSchemaStore.getState().forms["a|cors"]
    expect(form?.groups.flatMap((g) => g.fields.map((f) => f.key))).toEqual(["from_a"])
    expect(usePluginSchemaStore.getState().loading).toEqual({})
  })
})
