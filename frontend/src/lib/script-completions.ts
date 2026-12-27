// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Completions for the script plugin's editor: the members of `r` and the
// phase functions.

export interface ScriptCompletion {
  label: string
  type: "function" | "property" | "keyword"
  detail: string
  info?: string
}

export const SCRIPT_COMPLETIONS: ScriptCompletion[] = [
  // reading
  { label: "r.var", type: "function", detail: "r.var(name): any gateway variable", info: "r.var(\"remote_addr\"), r.var(\"request_uri\"), r.var(\"ctx_tier\"). A string, or undefined." },
  { label: "r.method", type: "property", detail: "HTTP method" },
  { label: "r.path", type: "property", detail: "Path, without the query" },
  { label: "r.query", type: "property", detail: "Query string, without the ?" },
  { label: "r.host", type: "property", detail: "Request host" },
  { label: "r.clientIp", type: "property", detail: "Client address" },
  { label: "r.routeId", type: "property", detail: "Route ID" },
  { label: "r.serviceId", type: "property", detail: "Service ID, when there is one" },
  { label: "r.consumer", type: "property", detail: "Authenticated consumer, when there is one" },
  { label: "r.status", type: "property", detail: "Answer status, a number (response, body, log)" },
  { label: "r.body", type: "property", detail: "Request body (request, with Read Request Body)" },
  { label: "r.phase", type: "property", detail: "The phase running" },
  { label: "r.arg", type: "function", detail: "r.arg(name): a query argument" },
  { label: "r.cookie", type: "function", detail: "r.cookie(name): a cookie" },
  { label: "r.header", type: "function", detail: "r.header(name): a request header", info: "Names are not case sensitive." },
  { label: "r.responseHeader", type: "function", detail: "r.responseHeader(name): an answer header (response, body)" },
  // changes, applied once the function returns
  { label: "r.setHeader", type: "function", detail: "r.setHeader(name, value)", info: "In request: a header sent upstream. In response: a header of the answer." },
  { label: "r.removeHeader", type: "function", detail: "r.removeHeader(name) (request, response)" },
  { label: "r.setVar", type: "function", detail: "r.setVar(name, value): sets ctx_<name>" },
  { label: "r.setPath", type: "function", detail: "r.setPath(path): the path sent upstream (request)" },
  { label: "r.setStatus", type: "function", detail: "r.setStatus(status) (response)" },
  { label: "r.respond", type: "function", detail: "r.respond(status, body, headers)", info: "In request: answers instead of the upstream. In response: replaces the answer. An object body is sent as JSON." },
  { label: "r.log", type: "function", detail: "r.log(...args): an info log line" },
  // phases
  { label: "function request(r)", type: "keyword", detail: "Before proxying" },
  { label: "function response(r)", type: "keyword", detail: "Once answered, before the answer goes out" },
  { label: "function body(r, text)", type: "keyword", detail: "With the answer's body; return the body to send" },
  { label: "function log(r)", type: "keyword", detail: "After the answer was sent" },
]
