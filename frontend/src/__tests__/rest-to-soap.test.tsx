// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react"
import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import RestToSoapEditor from "@/components/editors/rest-to-soap-editor"
import LegacyBodyTransformerEditor, { legacyTemplate } from "@/components/editors/legacy-body-transformer-editor"
import {
  SOAP_PRESETS,
  actionError,
  bodyPaths,
  escapeXml,
  parseTemplate,
  renderEnvelope,
  withRestToSoap,
} from "@/lib/rest-to-soap"
import { parseWsdl } from "@/lib/wsdl-parser"
import { PLUGINS } from "@/lib/constants"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"
import { PLUGIN_DOCS } from "@/lib/plugin-docs"
import { canOfferPlugin, isUnsupportedPlugin } from "@/lib/unsupported-plugins"

const xml = (s: string) => new DOMParser().parseFromString(s, "text/xml")
const wellFormed = (s: string) => !xml(s).querySelector("parsererror")

describe("rest-to-soap templates", () => {
  const body = { user: { name: "Ann & Bob", id: 0.1, tags: ["a"], nil: null, ok: true }, list: [{ id: "x1" }], "a b": "s" }
  const xmlOf = (t: string, b: unknown = body, escape = true) => {
    const out = renderEnvelope(t, b, escape)
    if ("error" in out) throw new Error(out.error)
    return out.xml
  }

  it("render body paths and defaults as the API Gateway does", () => {
    expect(xmlOf("<n>${$.user.name}</n>")).toBe("<n>Ann &amp; Bob</n>")
    expect(xmlOf("${$.list[0].id}|${ $['a b'] }|${$[\"a b\"]}")).toBe("x1|s|s")
    expect(xmlOf("${$.user.id}|${$.user.ok}|${$.user.tags}")).toBe("0.1|true|[&quot;a&quot;]")
    expect(xmlOf("[${$.user.nil}][${$.nope}][${$.list[3]}]")).toBe("[][][]")
    expect(xmlOf("${$.nope ?? <none/>}")).toBe("<none/>")
    expect(xmlOf("<n>{#jsonPath(#request.content, '$.user.name')}</n>")).toBe("<n>Ann &amp; Bob</n>")
    expect(xmlOf("$$5 costs $5")).toBe("$5 costs $5")
    expect(xmlOf("<e>${$.x}</e>", { x: "<b/>" }, false)).toBe("<e><b/></e>")
    // gateway variables are known per request
    expect(xmlOf("$arg_id ${ctx_user ?? svc}")).toBe("$arg_id svc")
  })

  it("escape values for text and attributes, refusing what XML cannot carry", () => {
    expect(escapeXml("<a href=\"x\">'&'</a>\t\n\r")).toBe("&lt;a href=&quot;x&quot;&gt;&apos;&amp;&apos;&lt;/a&gt;&#9;&#10;&#13;")
    expect(escapeXml("\u0001")).toBeNull()
    expect(escapeXml("\uFFFE")).toBeNull()
    expect(escapeXml("é\u{10FFFF}")).toBe("é\u{10FFFF}")
    expect(renderEnvelope("${$}", "\u0001")).toEqual({ error: "$ holds characters XML cannot carry" })
  })

  it("report the templates the API Gateway refuses", () => {
    for (const t of ["${", "${}", "${a-b}", "${$.}", "${$.a[x]}", "${$.a[*]}", "${$.*}", "${$a}", "{#request.headers['x'][0]}"]) {
      expect("error" in parseTemplate(t), t).toBe(true)
    }
    expect(bodyPaths("<a>${$.id}</a><b>${$.id}</b>{#jsonPath(#request.content, '$.x')}$arg_q")).toEqual(["$.id", "$.x"])
    expect(actionError("urn:a\"b")).toMatch(/printable/)
    expect(actionError("urn:${$.op}")).toBeNull()
    expect(actionError("${")).not.toBeNull()
  })

  it("drop optional text left empty and keep the other keys", () => {
    expect(withRestToSoap({ envelope: "e", soap_action: "a", charset: "utf-8", _meta: { disable: false } }, { soap_action: " ", charset: "" })).toEqual({
      envelope: "e",
      _meta: { disable: false },
    })
  })

  it("presets are well-formed envelopes once rendered with their samples", () => {
    for (const p of SOAP_PRESETS) {
      expect(p.envelope, p.id).not.toMatch(/\{%|\{\*|_body/)
      expect("error" in parseTemplate(p.envelope), p.id).toBe(false)
      const out = renderEnvelope(p.envelope, JSON.parse(p.sampleInput))
      expect("xml" in out && wellFormed(out.xml.replace(/\$[A-Za-z_]\w*/g, "x")), p.id).toBe(true)
      if (p.soapAction) expect(actionError(p.soapAction), p.id).toBeNull()
    }
  })
})

const WSDL = `<?xml version="1.0"?>
<definitions xmlns="http://schemas.xmlsoap.org/wsdl/" xmlns:soap12="http://schemas.xmlsoap.org/wsdl/soap12/"
  xmlns:soap="http://schemas.xmlsoap.org/wsdl/soap/" xmlns:xs="http://www.w3.org/2001/XMLSchema"
  xmlns:tns="urn:users" targetNamespace="urn:users">
  <types><xs:schema targetNamespace="urn:users">
    <xs:element name="GetUser"><xs:complexType><xs:sequence>
      <xs:element name="id" type="xs:string"/><xs:element name="first.name" type="xs:string"/>
    </xs:sequence></xs:complexType></xs:element>
  </xs:schema></types>
  <message name="GetUserIn"><part name="parameters" element="tns:GetUser"/></message>
  <message name="PingIn"><part name="text" type="xs:string"/></message>
  <portType name="Users">
    <operation name="GetUser"><input message="tns:GetUserIn"/></operation>
    <operation name="Ping"><input message="tns:PingIn"/></operation>
  </portType>
  <binding name="B12" type="tns:Users"><soap12:binding transport="http://schemas.xmlsoap.org/soap/http"/>
    <operation name="GetUser"><soap12:operation soapAction="urn:users/GetUser"/></operation>
  </binding>
  <binding name="B11" type="tns:Users"><soap:binding transport="http://schemas.xmlsoap.org/soap/http"/>
    <operation name="Ping"><soap:operation soapAction="urn:users/Ping"/></operation>
  </binding>
  <service name="UserService"/>
</definitions>`

describe("WSDL import", () => {
  it("fills envelopes from document/literal elements and parts, with the binding's action and version", () => {
    const result = parseWsdl(WSDL)!
    expect(result.serviceName).toBe("UserService")
    const [get, ping] = result.operations
    expect(get).toMatchObject({ name: "GetUser", fields: ["id", "first.name"], soapAction: "urn:users/GetUser", soapVersion: "1.2" })
    expect(get.envelope).toContain("<ns:GetUser>")
    expect(get.envelope).toContain("<id>${$.id}</id>")
    expect(get.envelope).toContain("<first.name>${$['first.name']}</first.name>")
    expect(get.envelope).toContain("http://www.w3.org/2003/05/soap-envelope")
    expect(ping).toMatchObject({ name: "Ping", fields: ["text"], soapAction: "urn:users/Ping", soapVersion: "1.1" })
    expect(ping.envelope).toContain("<ns:Ping>")
    for (const op of result.operations) {
      expect("error" in parseTemplate(op.envelope), op.name).toBe(false)
      const out = renderEnvelope(op.envelope, { id: "1", "first.name": "a", text: "t" })
      expect("xml" in out && wellFormed(out.xml), op.name).toBe(true)
    }
    expect(parseWsdl("<nope")).toBeNull()
  })
})

function Harness({ initial, onChange }: { initial: Record<string, unknown>; onChange: (c: Record<string, unknown>) => void }) {
  const [config, setConfig] = useState(initial)
  return (
    <RestToSoapEditor
      config={config}
      onChange={(c) => {
        setConfig(c)
        onChange(c)
      }}
      readOnly={false}
      policyName="rest-to-soap"
    />
  )
}

describe("RestToSoapEditor", () => {
  it("applies a preset with only the plugin's fields", () => {
    const onChange = vi.fn<(c: Record<string, unknown>) => void>()
    render(<Harness initial={{ request: "{* _body *}" }} onChange={onChange} />)
    fireEvent.click(screen.getByText("SOAP 1.2 envelope"))
    const saved = onChange.mock.calls.at(-1)![0]
    expect(saved).toMatchObject({ soap_version: "1.2", soap_action: "http://example.com/service/GetUser" })
    expect(saved.envelope).toContain("${$.id}")
    expect(screen.getByTestId("soap-preview").textContent).toContain("<id>123</id>")
    expect(screen.getByText(/Reads the JSON body \(\$\.id\)/)).toBeTruthy()
  })

  it("shows the API Gateway's refusals and the risk of unescaped values", () => {
    const onChange = vi.fn<(c: Record<string, unknown>) => void>()
    render(<Harness initial={{ envelope: "<e/>" }} onChange={onChange} />)
    fireEvent.change(screen.getByLabelText("Envelope"), { target: { value: "<e>${$.a[*]}</e>" } })
    expect(screen.getByText(/Envelope: invalid body path/)).toBeTruthy()
    fireEvent.change(screen.getByLabelText("SOAP action"), { target: { value: "a\"b" } })
    expect(screen.getByText(/SOAP action: printable/)).toBeTruthy()
    fireEvent.click(screen.getByLabelText("Escape values for XML"))
    expect(onChange.mock.calls.at(-1)![0].escape).toBe(false)
    expect(screen.getByText(/XML injection/)).toBeTruthy()
    fireEvent.change(screen.getByLabelText("SOAP action"), { target: { value: "" } })
    expect(onChange.mock.calls.at(-1)![0]).not.toHaveProperty("soap_action")
    fireEvent.click(screen.getByRole("button", { name: "SOAP 1.2" }))
    expect(onChange.mock.calls.at(-1)![0].soap_version).toBe("1.2")
  })
})

describe("body-transformer", () => {
  it("is read-only, with the way to rest-to-soap and xml-json", () => {
    const template = btoa("<a>{* _body.x *}</a>")
    expect(legacyTemplate({ template, template_is_base64: true })).toBe("<a>{* _body.x *}</a>")
    expect(legacyTemplate("<b/>")).toBe("<b/>")
    expect(legacyTemplate(undefined)).toBe("")
    render(
      <LegacyBodyTransformerEditor
        config={{ request: { template: "<a>{* _body.x *}</a>" } }}
        onChange={vi.fn()}
        readOnly={false}
        policyName="body-transformer"
      />,
    )
    expect(screen.getByRole("alert").textContent).toMatch(/rest-to-soap.*xml-json/)
    expect(screen.getByText("<a>{* _body.x *}</a>")).toBeTruthy()
    expect(screen.queryByRole("textbox")).toBeNull()
    expect(isUnsupportedPlugin("body-transformer")).toBe(true)
  })

  it("rest-to-soap and xml-json are offered, documented and run on the FuseOne Gateway", () => {
    for (const name of ["rest-to-soap", "xml-json"]) {
      expect(canOfferPlugin(name), name).toBe(true)
      expect(PLUGINS.find((p) => p.name === name)?.gatewayOnly, name).toBe(true)
      expect(PLUGIN_DOCS[name]?.relatedPlugins, name).toBeTruthy()
    }
    const form = PLUGIN_FORM_REGISTRY["xml-json"]
    expect(form.groups.flatMap((g) => g.fields.map((f) => f.key))).toEqual([
      "unwrap_envelope",
      "strip_namespaces",
      "fault_status",
      "max_body_size",
    ])
    expect(PLUGIN_DOCS["body-transformer"].overview).toMatch(/^Not run by the API Gateway/)
  })
})

describe("review155: WSDL wire names", () => {
  it("respects the schema's namespace and local element qualification", () => {
    const source = WSDL.replace("xmlns:tns=", 'xmlns:msg="urn:payload" xmlns:tns=')
      .replace('<xs:schema targetNamespace="urn:users">', '<xs:schema targetNamespace="urn:payload">')
      .replace('element="tns:GetUser"', 'element="msg:GetUser"')
      .replace('name="first.name"', 'form="qualified" name="first.name"')
    const doc = xml(parseWsdl(source)!.operations[0].envelope)
    const op = doc.getElementsByTagNameNS("urn:payload", "GetUser")[0]
    expect(op?.localName).toBe("GetUser")
    expect(op.children[0].namespaceURI).toBeNull()
    expect(op.children[1].namespaceURI).toBe("urn:payload")
  })

  it("keeps actions for identically named operations of different port types separate", () => {
    const source = WSDL.replace("</definitions>", `
      <portType name="Admin"><operation name="Ping"><input message="tns:PingIn"/></operation></portType>
      <binding name="Admin12" type="tns:Admin"><soap12:binding transport="http://schemas.xmlsoap.org/soap/http"/>
        <operation name="Ping"><soap12:operation soapAction="urn:admin/Ping"/></operation>
      </binding></definitions>`)
    const pings = parseWsdl(source)!.operations.filter(op => op.name === "Ping")
    expect(pings.map(p => [p.soapVersion, p.soapAction])).toEqual([["1.1", "urn:users/Ping"], ["1.2", "urn:admin/Ping"]])
  })

  it("offers both SOAP bindings for the same operation", () => {
    const source = WSDL.replace('<operation name="Ping"><soap:operation',
      '<operation name="GetUser"><soap:operation soapAction="urn:legacy"/></operation><operation name="Ping"><soap:operation')
    const choices = parseWsdl(source)!.operations.filter(op => op.name === "GetUser")
    expect(choices.map(op => op.soapAction)).toEqual(["urn:users/GetUser", "urn:legacy"])
  })

  it("takes the SOAP version from the binding even without an action", () => {
    const source = WSDL.replace('<soap12:operation soapAction="urn:users/GetUser"/>', "")
    expect(parseWsdl(source)!.operations[0].soapVersion).toBe("1.2")
  })
})
