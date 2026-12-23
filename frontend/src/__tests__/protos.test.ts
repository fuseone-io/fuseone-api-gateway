// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import {
  protoContent,
  protoKind,
  protoMethods,
  protoRequest,
  emptyProtoForm,
  formFromProto,
  PB_OPTIONS,
} from "@/lib/protos"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"

vi.mock("@/lib/api-client", () => ({
  api: {
    listResource: vi.fn(),
    updateResource: vi.fn(),
    deleteResource: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { useProtoStore } from "@/stores/proto-store"

const HELLO = `syntax = "proto3";
// the greeter
package helloworld;

service Greeter {
  rpc SayHello (HelloRequest) returns (HelloReply) {}
  /* rpc Old (A) returns (B); */
  rpc Chat (stream HelloRequest) returns (stream HelloReply);
  rpc Watch(HelloRequest) returns(stream HelloReply) {}
  rpc Ping (google.protobuf.Empty) returns (HelloReply);
}

service Admin { rpc Reset(HelloRequest) returns (HelloReply); }

message HelloRequest { string name = 1; }
message HelloReply { string message = 1; }
`

describe("protoContent", () => {
  it("keeps .proto files as text", () => {
    const bytes = new TextEncoder().encode('syntax = "proto3";')
    expect(protoContent("hello.proto", bytes)).toBe('syntax = "proto3";')
  })

  it("sends descriptor sets as base64", () => {
    const bytes = new Uint8Array([0x0a, 0x0b, 0xff, 0x00])
    expect(protoContent("hello.pb", bytes)).toBe("Cgv/AA==")
    expect(protoContent("api.protoset", bytes)).toBe("Cgv/AA==")
  })
})

describe("protoKind", () => {
  it("tells source from a base64 descriptor set", () => {
    expect(protoKind(HELLO)).toBe("source")
    expect(protoKind("CgtoZWxsby5wcm90bxIKaGVsbG93b3JsZA==")).toBe("descriptor")
    expect(protoKind("  CgtoZWxsby5w\ncm90bxIK  ")).toBe("descriptor")
    expect(protoKind("")).toBe("source")
  })
})

describe("protoMethods", () => {
  it("lists the unary methods of each service, package included", () => {
    expect(protoMethods(HELLO)).toEqual([
      { service: "helloworld.Greeter", methods: ["SayHello", "Ping"] },
      { service: "helloworld.Admin", methods: ["Reset"] },
    ])
  })

  it("knows nothing of descriptor sets", () => {
    expect(protoMethods("CgtoZWxsby5wcm90bxIKaGVsbG93b3JsZA==")).toEqual([])
  })

  it("leaves the package out when there is none", () => {
    expect(protoMethods("service S { rpc M (A) returns (B); }")).toEqual([{ service: "S", methods: ["M"] }])
  })
})

describe("protoRequest", () => {
  it("builds the body the gateway stores", () => {
    const form = { ...emptyProtoForm(), id: "hello", desc: " Greeter ", content: HELLO }
    expect(protoRequest(form)).toEqual({ ok: true, id: "hello", body: { desc: "Greeter", content: HELLO } })
  })

  it("leaves an empty description out", () => {
    const r = protoRequest({ ...emptyProtoForm(), id: "a.b-c_1", content: "x" })
    expect(r).toEqual({ ok: true, id: "a.b-c_1", body: { content: "x" } })
  })

  it("refuses ids the gateway refuses and empty or oversized content", () => {
    expect(protoRequest({ ...emptyProtoForm(), id: "", content: "x" })).toEqual({ ok: false, error: "id" })
    expect(protoRequest({ ...emptyProtoForm(), id: "a/b", content: "x" })).toEqual({ ok: false, error: "id" })
    expect(protoRequest({ ...emptyProtoForm(), id: "a".repeat(65), content: "x" })).toEqual({ ok: false, error: "id" })
    expect(protoRequest({ ...emptyProtoForm(), id: "a", content: "  " })).toEqual({ ok: false, error: "content" })
    expect(protoRequest({ ...emptyProtoForm(), id: "a", content: "x".repeat(1024 * 1024 + 1) })).toEqual({
      ok: false,
      error: "tooLarge",
    })
  })

  it("edits a stored proto", () => {
    expect(formFromProto({ id: "hello", desc: "d", content: HELLO })).toEqual({ id: "hello", desc: "d", content: HELLO })
  })
})

describe("grpc-transcode form", () => {
  const fields = PLUGIN_FORM_REGISTRY["grpc-transcode"].groups.flatMap((g) => g.fields)
  const field = (key: string) => fields.find((f) => f.key === key)

  it("covers every attribute of the plugin", () => {
    for (const key of ["proto_id", "service", "method", "deadline", "pb_option", "show_status_in_body", "status_detail_type", "max_resp_body_size"]) {
      expect(field(key), key).toBeDefined()
    }
    expect(field("max_resp_body_size")?.defaultValue).toBe(67108864)
    expect(field("status_detail_type")?.visibleWhen).toEqual({ field: "show_status_in_body", value: true })
  })

  it("names the pb_option values", () => {
    expect(PB_OPTIONS).toEqual([
      "enum_as_name",
      "enum_as_value",
      "int64_as_number",
      "int64_as_string",
      "int64_as_hexstring",
      "auto_default_values",
      "no_default_values",
      "use_default_values",
      "use_default_metatable",
    ])
    expect(field("pb_option")?.description).toContain("enum_as_value")
  })
})

describe("proto store", () => {
  beforeEach(() => {
    vi.mocked(api.listResource).mockReset()
    vi.mocked(api.updateResource).mockReset()
    vi.mocked(api.deleteResource).mockReset()
    useProtoStore.setState({ protos: [], loading: false, loaded: false })
  })

  it("reads the protos sorted by id", async () => {
    vi.mocked(api.listResource).mockResolvedValue({
      total: 2,
      list: [
        { key: "/apisix/protos/b", value: { id: "b", content: "x" } },
        { key: "/apisix/protos/a", value: { id: "a", content: "y" } },
      ],
    })
    await useProtoStore.getState().fetchProtos()
    expect(api.listResource).toHaveBeenCalledWith("protos")
    expect(useProtoStore.getState().protos.map((p) => p.id)).toEqual(["a", "b"])
    expect(useProtoStore.getState().loaded).toBe(true)
  })

  it("saves and deletes", async () => {
    vi.mocked(api.updateResource).mockResolvedValue({ value: { id: "a", content: "z" } })
    vi.mocked(api.deleteResource).mockResolvedValue({ data: null })
    useProtoStore.setState({ protos: [{ id: "a", content: "y" }, { id: "b", content: "x" }] })

    await useProtoStore.getState().saveProto("a", { content: "z" })
    expect(api.updateResource).toHaveBeenCalledWith("protos", "a", { content: "z" })
    expect(useProtoStore.getState().protos).toEqual([{ id: "a", content: "z" }, { id: "b", content: "x" }])

    await useProtoStore.getState().deleteProto("b")
    expect(api.deleteResource).toHaveBeenCalledWith("protos", "b")
    expect(useProtoStore.getState().protos.map((p) => p.id)).toEqual(["a"])
  })
})
