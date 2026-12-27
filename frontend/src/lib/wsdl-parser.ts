// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { SOAP_ENVELOPE_NS, type SoapVersion } from "@/lib/rest-to-soap"

export interface WsdlOperation {
  name: string
  binding?: string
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
        const msg = messageFields(definitions, inputMessage, name, targetNamespace)
        const matches = bindings.filter(b => b.port === portType.getAttribute("name") && b.operation === name)
        for (const binding of matches.length ? matches : [undefined]) {
          const soapVersion = binding?.soapVersion ?? "1.1"
          operations.push({
            name, inputMessage, outputMessage,
            binding: binding?.binding,
            fields: msg.fields.map(f => f.name),
            envelope: envelopeFor(msg.wrapper, msg.namespace, msg.fields, soapVersion),
            soapAction: binding?.soapAction,
            soapVersion,
          })
        }
      })
    }
    if (operations.length === 0) {
      for (const b of bindings) {
        const name = b.operation
        operations.push({
          name, binding: b.binding,
          inputMessage: `${name}Request`,
          outputMessage: `${name}Response`,
          fields: [],
          envelope: envelopeFor(name, targetNamespace, [], b.soapVersion),
          soapAction: b.soapAction,
          soapVersion: b.soapVersion,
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

const SOAP11 = "http://schemas.xmlsoap.org/wsdl/soap/"

function soapChild(el: Element, local: string) {
  return Array.from(el.children).find(c =>
    c.localName === local && (c.namespaceURI === WSDL_SOAP12 || c.namespaceURI === SOAP11),
  )
}

interface BindingOp {
  port: string
  binding: string
  operation: string
  soapAction?: string
  soapVersion: SoapVersion
}

function bindingOperations(definitions: Element): BindingOp[] {
  const found: BindingOp[] = []
  for (const binding of Array.from(definitions.children).filter(c => c.localName === "binding")) {
    const protocol = soapChild(binding, "binding")
    for (const op of Array.from(binding.children).filter(c => c.localName === "operation")) {
      const operation = op.getAttribute("name")
      const spec = soapChild(op, "operation")
      if (!operation || (!protocol && !spec)) continue
      found.push({
        port: stripPrefix(binding.getAttribute("type") || ""),
        binding: binding.getAttribute("name") || "",
        operation,
        soapAction: spec?.getAttribute("soapAction") || undefined,
        soapVersion: (spec ?? protocol)?.namespaceURI === WSDL_SOAP12 ? "1.2" : "1.1",
      })
    }
  }
  return found
}

interface Field {
  name: string
  namespace: string
}

function namespaceFor(element: Element, qname: string, fallback: string): string {
  const prefix = qname.includes(":") ? qname.split(":")[0] : null
  return element.lookupNamespaceURI(prefix) ?? fallback
}

// Only inline, simple wrappers are expanded. A referenced component can
// live in a different namespace from the WSDL service.
function messageFields(root: Element, message: string, operation: string, target: string) {
  const msg = byLocalName(root, "message").find(m => m.getAttribute("name") === message)
  const parts = msg ? byLocalName(msg, "part") : []
  const element = parts.length === 1 ? parts[0].getAttribute("element") : null
  if (!element) {
    const fields = parts.map(p => ({ name: p.getAttribute("name") || "", namespace: target })).filter(f => f.name)
    return { wrapper: operation, namespace: target, fields }
  }
  const wrapper = stripPrefix(element)
  const namespace = namespaceFor(parts[0], element, target)
  const decl = byLocalName(root, "element").find(e => e.getAttribute("name") === wrapper &&
    e.parentElement?.localName === "schema" && (e.parentElement.getAttribute("targetNamespace") || "") === namespace)
  const fields: Field[] = []
  if (decl) {
    const schema = decl.parentElement!
    const type = decl.getAttribute("type")
    const complex = type
      ? byLocalName(schema, "complexType").find(c => c.getAttribute("name") === stripPrefix(type))
      : decl
    for (const child of complex ? byLocalName(complex, "element") : []) {
      const ref = child.getAttribute("ref")
      const name = child.getAttribute("name") || stripPrefix(ref || "")
      if (!name || fields.some(f => f.name === name)) continue
      const form = child.getAttribute("form") || schema.getAttribute("elementFormDefault")
      fields.push({ name, namespace: ref ? namespaceFor(child, ref, namespace) : form === "qualified" ? namespace : "" })
    }
  }
  return { wrapper, namespace, fields }
}

function envelopeFor(wrapper: string, namespace: string, fields: Field[], version: SoapVersion): string {
  const prefixes = new Map<string, string>()
  function qualified(name: string, uri: string) {
    if (!uri) return name
    if (!prefixes.has(uri)) prefixes.set(uri, prefixes.size ? `ns${prefixes.size + 1}` : "ns")
    return `${prefixes.get(uri)}:${name}`
  }
  const tag = qualified(wrapper, namespace)
  const lines = fields.length ? fields.map(f => {
    const key = qualified(f.name, f.namespace)
    return `      <${key}>\${$${pathStep(f.name)}}</${key}>`
  }).join("\n") : "      <!-- Add the operation's fields here -->"
  const attrs = Array.from(prefixes, ([uri, prefix]) => {
    const value = uri.replaceAll("&", "&amp;").replaceAll('"', "&quot;").replaceAll("<", "&lt;").replaceAll("$", "&#36;")
    return ` xmlns:${prefix}="${value}"`
  }).join("")
  return `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="${SOAP_ENVELOPE_NS[version]}"${attrs}>
  <soap:Body>
    <${tag}>
${lines}
    </${tag}>
  </soap:Body>
</soap:Envelope>`
}

/** A field as a body path step: `.name`, or `['name']` for names a dot cannot take. */
function pathStep(field: string): string {
  return /^[^.[\]'" ]+$/.test(field) ? `.${field}` : `['${field}']`
}
