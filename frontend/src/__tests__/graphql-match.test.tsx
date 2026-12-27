// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import { graphqlFromVars, graphqlVars, parseRootFields, withGraphQL } from "@/lib/graphql-match"
import { GraphQLMatchFields } from "@/components/flow/graphql-match-fields"
import { apisixToApi, apiToAPISIX, type ApiDefinition } from "@/types/api"

describe("GraphQL filters as route vars", () => {
  it("are the vars the backend publishes: every root field in the list", () => {
    expect(graphqlVars({ operation: "query", name: "GetUser", root_fields: ["user", "posts"] })).toEqual([
      ["graphql_operation", "==", "query"],
      ["graphql_name", "==", "GetUser"],
      ["graphql_root_fields", "in", ["user", "posts"]],
    ])
    expect(graphqlVars({})).toEqual([])
    expect(graphqlVars(undefined)).toEqual([])
  })

  it("read back from route vars, the older `has` form included", () => {
    expect(graphqlFromVars([["graphql_root_fields", "in", ["a", "b"]], ["http_x", "==", "1"]])).toEqual({
      root_fields: ["a", "b"],
    })
    expect(graphqlFromVars([["graphql_root_fields", "has", "a"], ["graphql_operation", "==", "mutation"]])).toEqual({
      operation: "mutation",
      root_fields: ["a"],
    })
    expect(graphqlFromVars([["http_x", "==", "1"]])).toBeUndefined()
    expect(graphqlFromVars(undefined)).toBeUndefined()
  })

  it("survive the route conversion both ways", () => {
    const api = {
      id: "a",
      name: "example",
      description: "",
      status: "enabled",
      endpoint: { type: "roundrobin", nodes: [{ host: "example", port: 80, weight: 1 }] },
      flows: [
        {
          id: "f1",
          name: "users",
          entrypoint: { uri: "/graphql", hosts: [], methods: [], graphql: { operation: "query", root_fields: ["users"] } },
          policies: [],
        },
      ],
    } as unknown as ApiDefinition
    const { routes } = apiToAPISIX(api)
    expect(routes[0].data.vars).toEqual([
      ["graphql_operation", "==", "query"],
      ["graphql_root_fields", "in", ["users"]],
    ])
    const back = apisixToApi({ id: "r1", uri: "/graphql", vars: routes[0].data.vars, upstream: {} })
    expect(back.flows[0].entrypoint.graphql).toEqual({ operation: "query", root_fields: ["users"] })
  })
})

describe("GraphQL filter edits", () => {
  it("drop what is cleared, and the filter once empty", () => {
    expect(withGraphQL(undefined, { operation: "query" })).toEqual({ operation: "query" })
    expect(withGraphQL({ operation: "query", name: "A" }, { operation: undefined })).toEqual({ name: "A" })
    expect(withGraphQL({ name: "A" }, { name: "" })).toBeUndefined()
    expect(withGraphQL({ root_fields: ["a"] }, { root_fields: [] })).toBeUndefined()
  })

  it("split root fields on commas and spaces", () => {
    expect(parseRootFields(" user, posts  me,,")).toEqual(["user", "posts", "me"])
    expect(parseRootFields("")).toEqual([])
  })
})

describe("GraphQLMatchFields", () => {
  it("offers queries and mutations, not subscriptions, and says how it matches", () => {
    render(<GraphQLMatchFields value={undefined} onChange={() => {}} />)
    expect(screen.queryByText(/ainda nao aplica/i)).toBeNull()
    expect(screen.getByText(/todos os root fields/i)).toBeTruthy()
    fireEvent.click(screen.getByRole("combobox"))
    expect(screen.getAllByText("Query").length).toBeGreaterThan(0)
    expect(screen.getAllByText("Mutation").length).toBeGreaterThan(0)
    expect(screen.queryByText("Subscription")).toBeNull()
  })

  it("lets a comma be typed between root fields", () => {
    const onChange = vi.fn()
    const { rerender } = render(<GraphQLMatchFields value={undefined} onChange={onChange} />)
    const input = screen.getByPlaceholderText("user, posts") as HTMLInputElement
    fireEvent.change(input, { target: { value: "user," } })
    expect(onChange).toHaveBeenLastCalledWith({ root_fields: ["user"] })
    rerender(<GraphQLMatchFields value={{ root_fields: ["user"] }} onChange={onChange} />)
    expect(input.value).toBe("user,")
    fireEvent.change(input, { target: { value: "user, posts" } })
    expect(onChange).toHaveBeenLastCalledWith({ root_fields: ["user", "posts"] })
  })

  it("shows a value set elsewhere", () => {
    const { rerender } = render(<GraphQLMatchFields value={{ root_fields: ["a"] }} onChange={() => {}} />)
    const input = screen.getByPlaceholderText("user, posts") as HTMLInputElement
    expect(input.value).toBe("a")
    rerender(<GraphQLMatchFields value={{ root_fields: ["b", "c"] }} onChange={() => {}} />)
    expect(input.value).toBe("b, c")
  })

  it("flags a saved subscription filter the deploy refuses", () => {
    render(<GraphQLMatchFields value={{ operation: "subscription" }} onChange={() => {}} />)
    expect(screen.getByText(/deploy recusa/i)).toBeTruthy()
  })
})
