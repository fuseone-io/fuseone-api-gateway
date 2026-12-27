// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// rest-to-soap's envelope templates as the API Gateway reads them, for the
// editor's checks and preview: `${$.a.b}`, `${$.list[0]}` and `${$['a b']}`
// read the JSON request body; `$name` and `${name ?? default}` the
// gateway's variables; `$$` is a dollar sign; Gravitee's
// `{#jsonPath(#request.content, '$.a')}` reads as `${$.a}`.

export type SoapVersion = "1.1" | "1.2"

type Step = { key: string } | { index: number }

type Segment =
  | { lit: string }
  | { variable: string; fallback?: string }
  | { path: Step[]; source: string; fallback?: string }

export type ParsedTemplate = { segments: Segment[] } | { error: string }

const GRAVITEE = /\{#jsonPath\(\s*#request\.content\s*,\s*'([^']*)'\s*\)\}/g
const NAME_START = /[A-Za-z_]/
const NAME = /^[A-Za-z_][A-Za-z0-9_]*$/

function parsePath(path: string): Step[] | null {
  if (!path.startsWith("$")) return null
  let rest = path.slice(1)
  const steps: Step[] = []
  while (rest) {
    if (rest.startsWith(".")) {
      const after = rest.slice(1)
      const end = after.search(/[.[]/)
      const key = end < 0 ? after : after.slice(0, end)
      if (!key || key === "*" || /[\]'" ]/.test(key)) return null
      steps.push({ key })
      rest = end < 0 ? "" : after.slice(end)
    } else if (rest.startsWith("[")) {
      const end = rest.indexOf("]")
      if (end < 0) return null
      const inner = rest.slice(1, end)
      const quoted = /^'([^'"]*)'$/.exec(inner) ?? /^"([^'"]*)"$/.exec(inner)
      if (quoted) steps.push({ key: quoted[1] })
      else if (/^[0-9]+$/.test(inner)) steps.push({ index: Number(inner) })
      else return null
      rest = rest.slice(end + 1)
    } else {
      return null
    }
  }
  return steps
}

/** The template's parts, or why the API Gateway refuses it. */
export function parseTemplate(template: string): ParsedTemplate {
  const source = template.replace(GRAVITEE, (_, path: string) => `\${${path}}`)
  const gravitee = source.indexOf("{#")
  if (gravitee >= 0) {
    const end = source.indexOf("}", gravitee)
    const expr = source.slice(gravitee, end < 0 ? undefined : end + 1)
    return { error: `Gravitee expression ${expr} is not supported: use \${$.path} or the gateway's variables` }
  }
  const segments: Segment[] = []
  let lit = ""
  let rest = source
  const flush = () => {
    if (lit) segments.push({ lit })
    lit = ""
  }
  for (let i = rest.indexOf("$"); i >= 0; i = rest.indexOf("$")) {
    lit += rest.slice(0, i)
    const after = rest.slice(i + 1)
    if (after.startsWith("$")) {
      lit += "$"
      rest = after.slice(1)
    } else if (after.startsWith("{")) {
      const end = after.indexOf("}")
      if (end < 0) return { error: "${ without }" }
      const inner = after.slice(1, end)
      const split = inner.indexOf("??")
      const expr = (split < 0 ? inner : inner.slice(0, split)).trim()
      const fallback = split < 0 ? undefined : inner.slice(split + 2).trim()
      flush()
      if (expr.startsWith("$")) {
        const path = parsePath(expr)
        if (!path) return { error: `invalid body path ${expr}` }
        segments.push({ path, source: expr, fallback })
      } else if (NAME.test(expr)) {
        segments.push({ variable: expr, fallback })
      } else {
        return { error: `invalid variable \${${inner}}` }
      }
      rest = after.slice(end + 1)
    } else if (NAME_START.test(after.charAt(0))) {
      const name = /^[A-Za-z0-9_]+/.exec(after)![0]
      flush()
      segments.push({ variable: name })
      rest = after.slice(name.length)
    } else {
      lit += "$"
      rest = after
    }
  }
  lit += rest
  flush()
  return { segments }
}

/** The body paths a template reads, once each, in order. */
export function bodyPaths(template: string): string[] {
  const parsed = parseTemplate(template)
  if ("error" in parsed) return []
  const paths: string[] = []
  for (const s of parsed.segments) {
    if ("path" in s && !paths.includes(s.source)) paths.push(s.source)
  }
  return paths
}

function walk(value: unknown, steps: Step[]): unknown {
  let v = value
  for (const step of steps) {
    if ("key" in step) {
      if (v === null || typeof v !== "object" || Array.isArray(v)) return undefined
      v = (v as Record<string, unknown>)[step.key]
    } else {
      if (!Array.isArray(v)) return undefined
      v = v[step.index]
    }
    if (v === undefined) return undefined
  }
  return v
}

function text(v: unknown): string | undefined {
  if (v === undefined || v === null) return undefined
  if (typeof v === "string") return v
  return JSON.stringify(v)
}

// XML 1.0's Char production
function xmlChar(code: number): boolean {
  return (
    code === 0x9 || code === 0xa || code === 0xd ||
    (code >= 0x20 && code <= 0xd7ff) ||
    (code >= 0xe000 && code <= 0xfffd) ||
    (code >= 0x10000 && code <= 0x10ffff)
  )
}

const ESCAPES: Record<string, string> = {
  "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&apos;",
  "\t": "&#9;", "\n": "&#10;", "\r": "&#13;",
}

/** A value escaped as the API Gateway escapes it, or null when XML cannot carry it. */
export function escapeXml(value: string): string | null {
  let out = ""
  for (const c of value) {
    const code = c.codePointAt(0)!
    if (ESCAPES[c]) out += ESCAPES[c]
    else if (xmlChar(code)) out += c
    else return null
  }
  return out
}

/**
 * The envelope a request with `body` gets. Gateway variables are known only
 * per request: they show as `$name` (or their default).
 */
export function renderEnvelope(template: string, body: unknown, escape = true): { xml: string } | { error: string } {
  const parsed = parseTemplate(template)
  if ("error" in parsed) return parsed
  let xml = ""
  for (const s of parsed.segments) {
    if ("lit" in s) {
      xml += s.lit
      continue
    }
    if ("variable" in s) {
      xml += s.fallback ?? `$${s.variable}`
      continue
    }
    const value = text(walk(body, s.path))
    if (value === undefined) {
      xml += s.fallback ?? ""
      continue
    }
    const written = escape ? escapeXml(value) : value
    if (written === null) return { error: `${s.source} holds characters XML cannot carry` }
    xml += written
  }
  return { xml }
}

/** The SOAP action fits a quoted header parameter. */
export function headerSafeAction(action: string): boolean {
  return /^[\x20-\x7e]*$/.test(action) && !/["\\]/.test(action)
}

/** Why the API Gateway refuses this action template, if it does. */
export function actionError(action: string): string | null {
  const parsed = parseTemplate(action)
  if ("error" in parsed) return parsed.error
  const literal = parsed.segments.every((s) => "lit" in s)
  if (literal && !headerSafeAction(action.replace(/\$\$/g, "$"))) {
    return "printable ASCII only, without \" or \\"
  }
  return null
}

const OPTIONAL_TEXT = ["soap_action", "charset"] as const

/**
 * The configuration with `changes` applied: optional text left empty is
 * removed (the API Gateway refuses empty values); other keys are kept.
 */
export function withRestToSoap(
  config: Record<string, unknown>,
  changes: Record<string, unknown>,
): Record<string, unknown> {
  const next: Record<string, unknown> = { ...config, ...changes }
  for (const key of OPTIONAL_TEXT) {
    if (typeof next[key] === "string" && !(next[key] as string).trim()) delete next[key]
  }
  return next
}

export const SOAP_ENVELOPE_NS: Record<SoapVersion, string> = {
  "1.1": "http://schemas.xmlsoap.org/soap/envelope/",
  "1.2": "http://www.w3.org/2003/05/soap-envelope",
}

export interface SoapPreset {
  id: string
  name: string
  description: string
  envelope: string
  soapVersion: SoapVersion
  soapAction?: string
  sampleInput: string
}

export const SOAP_PRESETS: SoapPreset[] = [
  {
    id: "soap11-basic",
    name: "SOAP 1.1 envelope",
    description: "A SOAP 1.1 call with fields of the JSON body",
    soapVersion: "1.1",
    soapAction: "http://example.com/service/Request",
    envelope: `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="${SOAP_ENVELOPE_NS["1.1"]}">
  <soap:Header/>
  <soap:Body>
    <Request xmlns="http://example.com/service">
      <name>\${$.name}</name>
      <email>\${$.email}</email>
    </Request>
  </soap:Body>
</soap:Envelope>`,
    sampleInput: `{"name": "John", "email": "john@example.com"}`,
  },
  {
    id: "soap12-basic",
    name: "SOAP 1.2 envelope",
    description: "A SOAP 1.2 call; the action goes in the Content-Type",
    soapVersion: "1.2",
    soapAction: "http://example.com/service/GetUser",
    envelope: `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="${SOAP_ENVELOPE_NS["1.2"]}">
  <soap:Header/>
  <soap:Body>
    <GetUser xmlns="http://example.com/service">
      <id>\${$.id}</id>
    </GetUser>
  </soap:Body>
</soap:Envelope>`,
    sampleInput: `{"id": "123"}`,
  },
  {
    id: "soap11-wssecurity",
    name: "SOAP 1.1 with WS-Security",
    description: "A UsernameToken header filled from gateway variables, set by an earlier policy",
    soapVersion: "1.1",
    soapAction: "http://example.com/service/GetData",
    envelope: `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope
  xmlns:soap="${SOAP_ENVELOPE_NS["1.1"]}"
  xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd">
  <soap:Header>
    <wsse:Security>
      <wsse:UsernameToken>
        <wsse:Username>\${ctx_soap_user ?? service}</wsse:Username>
        <wsse:Password>\${ctx_soap_password}</wsse:Password>
      </wsse:UsernameToken>
    </wsse:Security>
  </soap:Header>
  <soap:Body>
    <GetData xmlns="http://example.com/service">
      <id>\${$.id}</id>
    </GetData>
  </soap:Body>
</soap:Envelope>`,
    sampleInput: `{"id": "456"}`,
  },
  {
    id: "soap11-operation",
    name: "SOAP operation from the URL",
    description: "The operation's fields from the body, the customer id from the query string",
    soapVersion: "1.1",
    soapAction: "http://example.com/service/GetCustomer",
    envelope: `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="${SOAP_ENVELOPE_NS["1.1"]}"
               xmlns:ns="http://example.com/service">
  <soap:Body>
    <ns:GetCustomer>
      <ns:customerId>$arg_id</ns:customerId>
      <ns:includeOrders>\${$.includeOrders ?? false}</ns:includeOrders>
    </ns:GetCustomer>
  </soap:Body>
</soap:Envelope>`,
    sampleInput: `{"includeOrders": true}`,
  },
  {
    id: "json-to-xml-flat",
    name: "XML without an envelope",
    description: "Plain XML (text/xml) for a backend that is not SOAP",
    soapVersion: "1.1",
    envelope: `<?xml version="1.0" encoding="UTF-8"?>
<Request>
  <name>\${$.name}</name>
  <price>\${$.price}</price>
  <category>\${$.category}</category>
</Request>`,
    sampleInput: `{"name": "Test Product", "price": 29.99, "category": "electronics"}`,
  },
]
