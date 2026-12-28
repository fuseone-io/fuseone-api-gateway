// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react"
import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import DeGraphQLEditor from "@/components/editors/degraphql-editor"
import { DEGRAPHQL_TEMPLATES, declaredVariables, renamedMappings, withDegraphql } from "@/lib/degraphql"
import { canOfferPlugin, isUnsupportedPlugin } from "@/lib/unsupported-plugins"

describe("degraphql helpers", () => {
  it("find the variables an operation declares", () => {
    expect(declaredVariables("query($id: ID!, $tag: [String] = [\"a\"]) { a(id: $id, t: $tag) { b(x: $id) } }")).toEqual([
      "id",
      "tag",
    ])
    expect(declaredVariables("{ me }")).toEqual([])
  })

  it("write only what the plugin reads, keeping the rest of the configuration", () => {
    const old = {
      query: "q",
      variables: ["q"],
      _variable_mappings: [{ rest_param: "q", graphql_var: "query", type: "String" }],
      max_req_body_size: 1024,
      _meta: { disable: false },
    }
    expect(withDegraphql(old, { variables: [] })).toEqual({ query: "q", max_req_body_size: 1024, _meta: { disable: false } })
    expect(withDegraphql(old, { operation_name: " Get " })).toEqual({
      query: "q",
      variables: ["q"],
      operation_name: "Get",
      max_req_body_size: 1024,
      _meta: { disable: false },
    })
    expect(withDegraphql({ query: "q", operation_name: "A" }, { operation_name: "" })).toEqual({ query: "q" })
  })

  it("spot mappings from the older editor that renamed parameters", () => {
    expect(renamedMappings({ _variable_mappings: [{ rest_param: "q", graphql_var: "query" }, { rest_param: "id", graphql_var: "id" }] })).toEqual([
      { rest_param: "q", graphql_var: "query" },
    ])
    expect(renamedMappings({})).toEqual([])
  })

  it("templates name the variables their queries declare", () => {
    for (const t of DEGRAPHQL_TEMPLATES) {
      expect(t.variables, t.name).toEqual(declaredVariables(t.query))
      expect(t.query.length, t.name).toBeLessThanOrEqual(1024)
    }
  })
})

describe("DeGraphQLEditor", () => {
  const props = (config: Record<string, unknown>, onChange: (c: Record<string, unknown>) => void = vi.fn()) => ({
    config,
    onChange,
    readOnly: false,
    policyName: "degraphql",
  })

  it("applies a template as the plugin's configuration", () => {
    const onChange = vi.fn()
    render(<DeGraphQLEditor {...props({ max_req_body_size: 10 }, onChange)} />)
    fireEvent.click(screen.getByText(DEGRAPHQL_TEMPLATES[0].name))
    expect(onChange).toHaveBeenLastCalledWith({
      query: DEGRAPHQL_TEMPLATES[0].query,
      variables: DEGRAPHQL_TEMPLATES[0].variables,
      max_req_body_size: 10,
    })
  })

  /** The editor inside a panel that keeps what it is given. */
  function Harness({ initial, onChange }: { initial: Record<string, unknown>; onChange: (c: Record<string, unknown>) => void }) {
    const [config, setConfig] = useState(initial)
    return (
      <DeGraphQLEditor
        {...props(config, (c: Record<string, unknown>) => {
          setConfig(c)
          onChange(c)
        })}
      />
    )
  }

  it("detects, adds and removes variables", () => {
    const onChange = vi.fn()
    render(<Harness initial={{ query: "query($id: ID!, $q: String) { a(id: $id, q: $q) }" }} onChange={onChange} />)
    fireEvent.click(screen.getByText(/Detectar/))
    expect(onChange).toHaveBeenLastCalledWith({ query: "query($id: ID!, $q: String) { a(id: $id, q: $q) }", variables: ["id", "q"] })
    fireEvent.change(screen.getByPlaceholderText("nome da variavel"), { target: { value: "extra" } })
    fireEvent.click(screen.getByLabelText("Adicionar variavel"))
    expect(onChange.mock.lastCall?.[0].variables).toEqual(["id", "q", "extra"])
    fireEvent.click(screen.getByLabelText("Remover id"))
    expect(onChange.mock.lastCall?.[0].variables).toEqual(["q", "extra"])
  })

  it("says how requests are converted, without promising path parameters", () => {
    render(<DeGraphQLEditor {...props({ query: "{ me }" })} />)
    expect(screen.getByText(/como texto/i)).toBeTruthy()
    expect(screen.getByText(/parametros de caminho/i)).toBeTruthy()
    expect(screen.queryByText(/REST Param/)).toBeNull()
  })

  it("flags renamed mappings and a query over the limit", () => {
    render(
      <DeGraphQLEditor
        {...props({
          query: "x".repeat(1025),
          variables: ["q"],
          _variable_mappings: [{ rest_param: "q", graphql_var: "query", type: "String" }],
        })}
      />,
    )
    expect(screen.getByText(/q -> query/)).toBeTruthy()
    expect(screen.getByText("1025/1024")).toBeTruthy()
  })
})

describe("degraphql in the console", () => {
  it("is offered: the gateway runs it", () => {
    expect(isUnsupportedPlugin("degraphql")).toBe(false)
    expect(canOfferPlugin("degraphql")).toBe(true)
  })
})

describe("degraphql variable detection", () => {
  it("ignores strings, comments and block strings", () => {
    const query = [
      'query Search($id: ID!) {',
      '  # $retired: ID!',
      '  find(id: $id, text: "price $usd: 5", more: """$note: text""")',
      '}',
    ].join("\n")
    expect(declaredVariables(query)).toEqual(["id"])
  })

  it("accepts a comment between the name and colon", () => {
    expect(declaredVariables("query Q($code # filter\n: ID!) { find(code: $code) }")).toEqual(["code"])
  })
})
