// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Protocol buffer definitions for grpc-transcode: the gateway's `protos`
// resource holds a .proto file's text or a base64 FileDescriptorSet.

export interface Proto {
  id: string
  name?: string
  desc?: string
  content: string
  create_time?: number
  update_time?: number
}

export interface ProtoForm {
  id: string
  desc: string
  content: string
}

export interface ProtoServiceMethods {
  /** Full name, package included: what grpc-transcode's `service` takes. */
  service: string
  /** Unary methods only: streams cannot be transcoded. */
  methods: string[]
}

/** grpc-transcode's `pb_option` values, by group. */
export const PB_OPTIONS = [
  "enum_as_name",
  "enum_as_value",
  "int64_as_number",
  "int64_as_string",
  "int64_as_hexstring",
  "auto_default_values",
  "no_default_values",
  "use_default_values",
  "use_default_metatable",
] as const

const ID = /^[A-Za-z0-9\-_.]{1,64}$/
const MAX_CONTENT = 1024 * 1024
const BASE64 = /^[A-Za-z0-9+/]+={0,2}$/

export const emptyProtoForm = (): ProtoForm => ({ id: "", desc: "", content: "" })

export const formFromProto = (p: Proto): ProtoForm => ({ id: p.id, desc: p.desc ?? "", content: p.content })

/** A file's content as the gateway stores it: `.proto` files as text,
 * anything else (descriptor sets from `protoc --descriptor_set_out`) as base64. */
export function protoContent(fileName: string, bytes: Uint8Array): string {
  if (fileName.toLowerCase().endsWith(".proto")) return new TextDecoder().decode(bytes)
  let binary = ""
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000))
  }
  return btoa(binary)
}

/** Whether content is .proto source or a base64 descriptor set. */
export function protoKind(content: string): "source" | "descriptor" {
  const compact = content.replace(/\s+/g, "")
  return compact.length > 0 && BASE64.test(compact) ? "descriptor" : "source"
}

/** The services and unary methods a .proto source declares (none for a
 * descriptor set, which the console does not decode). */
export function protoMethods(content: string): ProtoServiceMethods[] {
  if (protoKind(content) !== "source") return []
  const src = content.replace(/\/\*[\s\S]*?\*\//g, " ").replace(/\/\/[^\n]*/g, " ")
  const pkg = /\bpackage\s+([\w.]+)\s*;/.exec(src)?.[1]
  const out: ProtoServiceMethods[] = []
  const service = /\bservice\s+(\w+)\s*\{/g
  for (let m = service.exec(src); m; m = service.exec(src)) {
    const body = serviceBody(src, service.lastIndex)
    const methods: string[] = []
    const rpc = /\brpc\s+(\w+)\s*\(\s*(stream\s+)?[\w.]+\s*\)\s*returns\s*\(\s*(stream\s+)?[\w.]+\s*\)/g
    for (let r = rpc.exec(body); r; r = rpc.exec(body)) {
      if (!r[2] && !r[3]) methods.push(r[1])
    }
    out.push({ service: pkg ? `${pkg}.${m[1]}` : m[1], methods })
  }
  return out
}

/** The text of a block, from just after its `{` to its matching `}`. */
function serviceBody(src: string, start: number): string {
  let depth = 1
  for (let i = start; i < src.length; i++) {
    if (src[i] === "{") depth++
    else if (src[i] === "}" && --depth === 0) return src.slice(start, i)
  }
  return src.slice(start)
}

export type ProtoRequest =
  | { ok: true; id: string; body: { desc?: string; content: string } }
  | { ok: false; error: "id" | "content" | "tooLarge" }

/** The id and body to store, or which field is wrong. */
export function protoRequest(form: ProtoForm): ProtoRequest {
  const id = form.id.trim()
  if (!ID.test(id)) return { ok: false, error: "id" }
  if (!form.content.trim()) return { ok: false, error: "content" }
  if (new TextEncoder().encode(form.content).length > MAX_CONTENT) return { ok: false, error: "tooLarge" }
  const desc = form.desc.trim()
  return { ok: true, id, body: desc ? { desc, content: form.content } : { content: form.content } }
}
