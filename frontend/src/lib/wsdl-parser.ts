// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { SOAP_ENVELOPE_NS, type SoapVersion } from "@/lib/rest-to-soap"

export interface WsdlOperation {
  name: string
  inputMessage: string
  outputMessage: string
  /** The fields of the request, each read from the JSON body. */
  fields: string[]
  /** rest-to-soap's envelope for the operation. */
  envelope: string
  soapAction?: string
  soapVersion: SoapVersion
}

export interface WsdlParseResult {
  serviceName: string
  targetNamespace: string
  operations: WsdlOperation[]
}

const WSDL_SOAP12 = "http://schemas.xmlsoap.org/wsdl/soap12/"

/**
 * Lightweight WSDL 1.1 parser using the browser's DOMParser: the
 * operations of the port types, with rest-to-soap envelopes whose fields
 * come from the input message (its parts, or the elements of the element
 * a document/literal part names), and the binding's SOAP action and version.
 */
export function parseWsdl(wsdlXml: string): WsdlParseResult | null {
  try {
    const doc = new DOMParser().parseFromString(wsdlXml, "text/xml")
    if (doc.querySelector("parsererror")) return null
    const definitions = doc.documentElement
    const targetNamespace = definitions.getAttribute("targetNamespace") || "http://example.com/service"
    const serviceName = byLocalName(definitions, "service")[0]?.getAttribute("name") || "UnknownService"
    const bindings = bindingOperations(definitions)

    const operations: WsdlOperation[] = []
    for (const portType of byLocalName(definitions, "portType")) {
      byLocalName(portType, "operation").forEach((op, j) => {
        const name = op.getAttribute("name") || `Operation${j}`
        const inputMessage = stripPrefix(byLocalName(op, "input")[0]?.getAttribute("message") || "Request")
        const outputMessage = stripPrefix(byLocalName(op, "output")[0]?.getAttribute("message") || "Response")
        const { wrapper, fields } = messageFields(definitions, inputMessage, name)
        const binding = bindings.get(name)
        const soapVersion = binding?.soapVersion ?? "1.1"
        operations.push({
          name,
          inputMessage,
          outputMessage,
          fields,
          envelope: envelopeFor(wrapper, targetNamespace, fields, soapVersion),
          soapAction: binding?.soapAction,
          soapVersion,
        })
      })
    }
    // only a binding: its operations, without fields
    if (operations.length === 0) {
      for (const [name, binding] of bindings) {
        operations.push({
          name,
          inputMessage: `${name}Request`,
          outputMessage: `${name}Response`,
          fields: [],
          envelope: envelopeFor(name, targetNamespace, [], binding.soapVersion),
          soapAction: binding.soapAction,
          soapVersion: binding.soapVersion,
        })
      }
    }
    return { serviceName, targetNamespace, operations }
  } catch {
    return null
  }
}

function byLocalName(root: Element, name: string): Element[] {
  return Array.from(root.getElementsByTagNameNS("*", name))
}

function stripPrefix(name: string): string {
  const idx = name.indexOf(":")
  return idx >= 0 ? name.substring(idx + 1) : name
}

/** Each binding operation's SOAP action and version, by name. */
function bindingOperations(definitions: Element): Map<string, { soapAction?: string; soapVersion: SoapVersion }> {
  const found = new Map<string, { soapAction?: string; soapVersion: SoapVersion }>()
  for (const binding of byLocalName(definitions, "binding")) {
    for (const op of Array.from(binding.children).filter((c) => c.localName === "operation")) {
      const name = op.getAttribute("name")
      if (!name || found.has(name)) continue
      const soapOp = Array.from(op.children).find((c) => c.localName === "operation")
      const action = soapOp?.getAttribute("soapAction") || undefined
      found.set(name, {
        soapAction: action,
        soapVersion: soapOp?.namespaceURI === WSDL_SOAP12 ? "1.2" : "1.1",
      })
    }
  }
  return found
}

/**
 * The request's wrapper element and fields: a part naming an element
 * (document/literal) gives that element and its child elements; other
 * parts are fields of an element named after the operation.
 */
function messageFields(definitions: Element, messageName: string, operation: string): { wrapper: string; fields: string[] } {
  const message = byLocalName(definitions, "message").find((m) => m.getAttribute("name") === messageName)
  const parts = message ? byLocalName(message, "part") : []
  const element = parts.length === 1 ? parts[0].getAttribute("element") : null
  if (element) {
    const wrapper = stripPrefix(element)
    const declared = byLocalName(definitions, "element").find(
      (e) => e.getAttribute("name") === wrapper && e.parentElement?.localName === "schema",
    )
    const fields = declared
      ? byLocalName(declared, "element").map((e) => e.getAttribute("name") || stripPrefix(e.getAttribute("ref") || ""))
      : []
    return { wrapper, fields: fields.filter((f, i) => f && fields.indexOf(f) === i) }
  }
  const fields = parts.map((p) => p.getAttribute("name") || "").filter(Boolean)
  return { wrapper: operation, fields }
}

function envelopeFor(wrapper: string, namespace: string, fields: string[], version: SoapVersion): string {
  const lines =
    fields.length > 0
      ? fields.map((f) => `      <ns:${f}>\${$${pathStep(f)}}</ns:${f}>`).join("\n")
      : `      <!-- the operation's fields, e.g. <ns:id>\${$.id}</ns:id> -->`
  return `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="${SOAP_ENVELOPE_NS[version]}"
               xmlns:ns="${namespace}">
  <soap:Body>
    <ns:${wrapper}>
${lines}
    </ns:${wrapper}>
  </soap:Body>
</soap:Envelope>`
}

/** A field as a body path step: `.name`, or `['name']` for names a dot cannot take. */
function pathStep(field: string): string {
  return /^[^.[\]'" ]+$/.test(field) ? `.${field}` : `['${field}']`
}
