// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Snippets and helpers for the `script` plugin's editor. Scripts are
// JavaScript run by the gateway's QuickJS engine: a function per phase,
// each given `r` (see the console docs, "Scripting Customizado").

import { javascriptLanguage } from "@codemirror/lang-javascript"

export type ScriptPhase = "request" | "response" | "body" | "log"

export const SCRIPT_PHASES: { name: ScriptPhase; label: string; signature: string; description: string }[] = [
  { name: "request", label: "Request", signature: "request(r)", description: "Before proxying: change the request or answer in its place" },
  { name: "response", label: "Response", signature: "response(r)", description: "Once answered: change the status and headers, or replace the answer" },
  { name: "body", label: "Body", signature: "body(r, text)", description: "With the answer's body: return the body to send, or nothing to keep it" },
  { name: "log", label: "Log", signature: "log(r)", description: "After the answer was sent" },
]

const SKELETONS: Record<ScriptPhase, string> = {
  request: "function request(r) {\n  // before proxying\n}\n",
  response: "function response(r) {\n  // once the answer's status and headers are known\n}\n",
  body: "function body(r, text) {\n  // return the body to send, or nothing to keep it\n  return text\n}\n",
  log: "function log(r) {\n  // after the answer was sent\n}\n",
}

export const SCRIPT_STARTER = SKELETONS.request

type JSNode = ReturnType<typeof javascriptLanguage.parser.parse>["topNode"]

function significant(node: JSNode | null): JSNode | null {
  while (node?.name === "LineComment" || node?.name === "BlockComment") node = node.nextSibling
  return node
}

function isFunction(node: JSNode | null): boolean {
  while (node?.name === "ParenthesizedExpression") node = significant(node.firstChild?.nextSibling ?? null)
  return node?.name === "FunctionExpression" || node?.name === "ArrowFunction"
}

/** Check direct declarations in the script, never inside a function or block.
 * QuickJS reads globalThis. Do not evaluate untrusted source in the browser. */
export function declaredPhases(source: string): { phases: ScriptPhase[]; unreachable: ScriptPhase[] } {
  const root = javascriptLanguage.parser.parse(source).topNode
  const text = (node: JSNode) => source.slice(node.from, node.to)
  const declared = new Set<string>()
  const lexical = new Set<string>()

  for (let statement = root.firstChild; statement; statement = statement.nextSibling) {
    if (statement.name === "FunctionDeclaration") {
      const name = statement.getChild("VariableDefinition")
      if (name) declared.add(text(name))
    } else if (statement.name === "VariableDeclaration") {
      for (const name of statement.getChildren("VariableDefinition")) {
        if (!statement.getChild("var")) {
          lexical.add(text(name))
          continue
        }
        const eq = significant(name.nextSibling)
        if (eq?.name === "Equals" && isFunction(significant(eq.nextSibling))) declared.add(text(name))
      }
    } else if (statement.name === "ExpressionStatement") {
      const assign = statement.getChild("AssignmentExpression")
      const eq = assign?.getChild("Equals")
      const target = assign?.firstChild
      if (target?.name !== "MemberExpression" || !eq || !isFunction(significant(eq.nextSibling))) continue
      const member = text(target).match(/^globalThis\s*(?:\.\s*(\w+)|\[\s*["'](\w+)["']\s*\])$/)
      if (member) declared.add(member[1] ?? member[2])
    }
  }
  const order = SCRIPT_PHASES.map((p) => p.name)
  return {
    phases: order.filter((n) => declared.has(n)),
    unreachable: order.filter((n) => lexical.has(n) && !declared.has(n)),
  }
}

/** `source` with an empty function for `phase` after it, unless it
 * declares one already. */
export function addPhase(source: string, phase: ScriptPhase): string {
  const { phases, unreachable } = declaredPhases(source)
  if (phases.includes(phase) || unreachable.includes(phase)) return source
  const base = source.trimEnd()
  return (base ? `${base}\n\n` : "") + SKELETONS[phase]
}

export interface ScriptSnippet {
  id: string
  title: string
  description: string
  category: "headers" | "security" | "transform" | "logging" | "routing"
  /** The phase functions `code` declares, in their order of execution. */
  phases: ScriptPhase[]
  code: string
}

export const SCRIPT_LIBRARY: ScriptSnippet[] = [
  {
    id: "add-header",
    title: "Add Custom Header",
    description: "Add headers to the request before it reaches the upstream",
    category: "headers",
    phases: ["request"],
    code: `function request(r) {
  r.setHeader("X-Custom-Source", "fuseone-gateway")
  r.setHeader("X-Request-Time", String(Date.now() / 1000))
}
`,
  },
  {
    id: "copy-header",
    title: "Copy Header Value",
    description: "Copy a header value to another header name",
    category: "headers",
    phases: ["request"],
    code: `function request(r) {
  const auth = r.header("Authorization")
  if (auth !== undefined) {
    r.setHeader("X-Original-Auth", auth)
  }
}
`,
  },
  {
    id: "reject-ip-range",
    title: "Reject by IP Address",
    description: "Block requests from listed client addresses (for CIDR ranges, prefer ip-restriction)",
    category: "security",
    phases: ["request"],
    code: `const BLOCKED = new Set([
  "192.168.1.100",
  "10.0.0.50",
])

function request(r) {
  if (BLOCKED.has(r.clientIp)) {
    return r.respond(403, { error: "Forbidden" })
  }
}
`,
  },
  {
    id: "require-header",
    title: "Require Specific Header",
    description: "Reject requests missing a required header",
    category: "security",
    phases: ["request"],
    code: `function request(r) {
  const key = r.header("X-API-Key")
  if (key === undefined || key === "") {
    return r.respond(401, { error: "Missing X-API-Key header" })
  }
}
`,
  },
  {
    id: "log-request",
    title: "Log Request Details",
    description: "Log method, URI, host and user agent once the answer was sent",
    category: "logging",
    phases: ["log"],
    code: `function log(r) {
  r.log("[DEBUG]", r.method, r.var("request_uri"),
    "| Host:", r.host ?? "-",
    "| UA:", r.header("User-Agent") ?? "-",
    "| status:", r.status)
}
`,
  },
  {
    id: "log-body",
    title: "Log Request Body",
    description: "Log POST and PUT bodies in a test environment with synthetic data only (enable Read Request Body)",
    category: "logging",
    phases: ["request"],
    code: `// Turn on "Read Request Body" in the limits below: r.body is empty otherwise.
function request(r) {
  if ((r.method === "POST" || r.method === "PUT") && r.body !== undefined) {
    r.log("[DEBUG] Request body:", r.body)
  }
}
`,
  },
  {
    id: "transform-json-field",
    title: "Transform JSON Field",
    description: "Rename or remove fields of the upstream's JSON answer",
    category: "transform",
    phases: ["body"],
    code: `function body(r, text) {
  let data
  try {
    data = JSON.parse(text)
  } catch (e) {
    return // not JSON: sent as it is
  }
  if (data === null || typeof data !== "object") return

  // Rename a field
  if ("old_field" in data) {
    data.new_field = data.old_field
    delete data.old_field
  }
  // Remove a sensitive field
  delete data.password

  return JSON.stringify(data)
}
`,
  },
  {
    id: "inject-timestamp",
    title: "Inject Timestamp",
    description: "Add the time and the request ID (from the request-id plugin) to the JSON answer",
    category: "transform",
    phases: ["body"],
    code: `function body(r, text) {
  let data
  try {
    data = JSON.parse(text)
  } catch (e) {
    return
  }
  if (data === null || typeof data !== "object" || Array.isArray(data)) return

  data.timestamp = Date.now() / 1000
  data.request_id = r.responseHeader("X-Request-Id") ?? r.header("X-Request-Id") ?? ""
  return JSON.stringify(data)
}
`,
  },
  {
    id: "route-by-header",
    title: "Route by Header Value",
    description: "Send v2 callers to the v2 paths (for another upstream, prefer traffic-split)",
    category: "routing",
    phases: ["request"],
    code: `function request(r) {
  if (r.header("X-API-Version") === "v2") {
    r.setPath("/v2" + r.path)
  }
}
`,
  },
  {
    id: "maintenance-mode",
    title: "Maintenance Mode",
    description: "Return a maintenance response for all requests",
    category: "routing",
    phases: ["request"],
    code: `const ENABLED = false // set to true to answer every request with 503

function request(r) {
  if (ENABLED) {
    return r.respond(503,
      { error: "Service temporarily unavailable", message: "Scheduled maintenance in progress" },
      { "Retry-After": "3600" })
  }
}
`,
  },
  {
    id: "cors-preflight",
    title: "Custom CORS Handler",
    description: "Answer preflights for listed origins. Prefer cors for cacheable upstreams with Vary.",
    category: "security",
    phases: ["request", "response"],
    code: `const ALLOWED = new Set([
  "https://app.example.com",
  "https://admin.example.com",
])

function corsHeaders(origin) {
  return {
    "Access-Control-Allow-Origin": origin,
    "Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, OPTIONS",
    "Access-Control-Allow-Headers": "Content-Type, Authorization",
    "Access-Control-Max-Age": "3600",
  }
}

function request(r) {
  const origin = r.header("Origin")
  if (r.method === "OPTIONS" && origin !== undefined) {
    const allowed = ALLOWED.has(origin) ? corsHeaders(origin) : {}
    return r.respond(204, "", { ...allowed, Vary: "Origin" })
  }
}

function response(r) {
  // Missing and denied origins matter to caches too. The script API reads
  // only one Vary line. Preserve all lines and avoid caching in that case.
  if (r.responseHeader("Vary") === undefined) {
    r.setHeader("Vary", "Origin")
  } else {
    r.setHeader("Cache-Control", "no-store")
  }
  const origin = r.header("Origin")
  if (origin !== undefined && ALLOWED.has(origin)) {
    for (const [name, value] of Object.entries(corsHeaders(origin))) {
      r.setHeader(name, value)
    }
  }
}
`,
  },
  {
    id: "response-wrapper",
    title: "Wrap Response in Envelope",
    description: "Wrap the upstream's JSON answer in a standard envelope",
    category: "transform",
    phases: ["response", "body"],
    code: `function response(r) {
  r.setHeader("X-Response-Wrapped", "true")
}

function body(r, text) {
  let data
  try {
    data = JSON.parse(text)
  } catch (e) {
    return
  }
  return JSON.stringify({ status: r.status, route: r.routeId, data })
}
`,
  },
]

export const SCRIPT_CATEGORIES: Record<string, { label: string; color: string }> = {
  headers: { label: "Headers", color: "text-blue-500 bg-blue-500/10" },
  security: { label: "Security", color: "text-red-500 bg-red-500/10" },
  transform: { label: "Transform", color: "text-purple-500 bg-purple-500/10" },
  logging: { label: "Logging", color: "text-green-500 bg-green-500/10" },
  routing: { label: "Routing", color: "text-amber-500 bg-amber-500/10" },
}

/** What a serverless-* (Lua) function becomes in the script plugin. */
export const LUA_TO_SCRIPT: { lua: string; script: string }[] = [
  { lua: "phase rewrite / access / before_proxy", script: "function request(r)" },
  { lua: "phase header_filter", script: "function response(r)" },
  { lua: "phase body_filter", script: "function body(r, text) — returns the whole body to send" },
  { lua: "phase log", script: "function log(r)" },
  { lua: "ngx.req.get_headers()", script: "r.header(name)" },
  { lua: "ngx.req.set_header(name, value)", script: "r.setHeader(name, value) in request" },
  { lua: "ngx.header[name] = value", script: "r.setHeader(name, value) in response" },
  { lua: "ngx.var.remote_addr, ngx.var.<name>", script: "r.clientIp, r.var(\"<name>\")" },
  { lua: "ngx.req.get_method(), ngx.var.uri", script: "r.method, r.path" },
  { lua: "ngx.req.get_uri_args()[name]", script: "r.arg(name)" },
  { lua: "ngx.req.read_body(); ngx.req.get_body_data()", script: "r.body, with Read Request Body" },
  { lua: "ngx.status = s; ngx.say(body); ngx.exit(s)", script: "return r.respond(s, body, headers)" },
  { lua: "ngx.req.set_uri(path)", script: "r.setPath(path)" },
  { lua: "ngx.log(level, ...)", script: "r.log(...)" },
  { lua: "ctx.var.<name> = value", script: "r.setVar(name, value), read as ctx_<name>" },
  { lua: "require(\"cjson\")", script: "JSON.parse / JSON.stringify" },
  { lua: "ngx.req.set_body_data(...)", script: "No request body rewrite. Move this transformation to the upstream service." },
  { lua: "require(\"resty.http\")", script: "Use the http-callout plugin for an HTTP request outside the script." },
]
