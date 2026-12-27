// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import {
  SCRIPT_LIBRARY,
  SCRIPT_PHASES,
  addPhase,
  declaredPhases,
  LUA_TO_SCRIPT,
} from "@/lib/script-library"
import ScriptEditor from "@/components/editors/scripting-editor"
import LegacyLuaEditor from "@/components/editors/legacy-lua-editor"
import { RICH_EDITOR_PLUGINS } from "@/components/flow/plugin-config-panel"

type Action = unknown[]

/** A stand-in for the gateway's `r`, recording what a phase asks for. */
function fakeR(phase: string, vars: Record<string, string> = {}) {
  const actions: Action[] = []
  const v = (n: string) => vars[n]
  const hname = (n: string) => String(n).toLowerCase().replace(/-/g, "_")
  return {
    actions,
    r: {
      phase,
      var: v,
      get method() { return v("request_method") },
      get path() { return v("uri") },
      get query() { return v("args") },
      get host() { return v("host") },
      get clientIp() { return v("remote_addr") },
      get routeId() { return v("route_id") },
      get serviceId() { return v("service_id") },
      get consumer() { return v("consumer_name") },
      get status() { return vars.status === undefined ? undefined : Number(vars.status) },
      get body() { return v("request_body") },
      arg: (n: string) => v("arg_" + n),
      cookie: (n: string) => v("cookie_" + n),
      header: (n: string) => v("http_" + hname(n)),
      responseHeader: (n: string) => v("sent_http_" + hname(n)),
      setHeader: (n: string, val: unknown) => actions.push(["set_header", n, String(val)]),
      removeHeader: (n: string) => actions.push(["remove_header", n]),
      setVar: (n: string, val: unknown) => actions.push(["var", n, String(val)]),
      setPath: (p: string) => actions.push(["path", p]),
      setStatus: (s: number) => actions.push(["status", s]),
      respond: (status: number, body: unknown, headers?: Record<string, string>) =>
        actions.push(["respond", status, body, headers ?? {}]),
      log: (...args: unknown[]) => actions.push(["log", args.map(String).join(" ")]),
    },
  }
}

/** The phase functions a source declares, as the gateway takes them from
 * its global scope. */
function load(source: string): Record<string, (...a: unknown[]) => unknown> {
  const names = SCRIPT_PHASES.map((p) => p.name)
  const pick = names.map((n) => `${n}: typeof ${n} === "function" ? ${n} : undefined`).join(", ")
  return new Function(`"use strict";\n${source}\n;return { ${pick} };`)()
}

describe("script library", () => {
  it("ports every snippet to the script plugin's JavaScript API", () => {
    expect(SCRIPT_LIBRARY.length).toBeGreaterThanOrEqual(12)
    for (const s of SCRIPT_LIBRARY) {
      expect(s.code, s.id).not.toMatch(/\bngx\.|return function\s*\(conf|\bend\s*$|\blocal\s/m)
      const fns = load(s.code)
      const declared = Object.entries(fns).filter(([, f]) => f).map(([n]) => n)
      expect(declared, s.id).toEqual(s.phases)
      expect(declaredPhases(s.code).phases, s.id).toEqual(s.phases)
    }
  })

  it("runs each phase of each snippet against a stand-in r", () => {
    const vars = {
      request_method: "POST", uri: "/orders", host: "api.example.com", remote_addr: "203.0.113.9",
      route_id: "r1", http_authorization: "Bearer t", http_x_api_key: "k", http_origin: "https://app.example.com",
      http_x_api_version: "v2", request_body: "{\"a\":1}", status: "200",
    }
    for (const s of SCRIPT_LIBRARY) {
      const fns = load(s.code)
      for (const phase of s.phases) {
        const { r } = fakeR(phase, vars)
        const args = phase === "body" ? [r, "{\"old_field\":1,\"password\":\"x\",\"data\":[1]}"] : [r]
        expect(() => fns[phase](...args), `${s.id} ${phase}`).not.toThrow()
      }
    }
  })

  it("keeps the behaviour the Lua snippets had", () => {
    const run = (id: string, phase: string, vars: Record<string, string> = {}, text?: string) => {
      const s = SCRIPT_LIBRARY.find((x) => x.id === id)!
      const { r, actions } = fakeR(phase, vars)
      const out = load(s.code)[phase](r, text)
      return { actions, out }
    }
    expect(run("add-header", "request").actions).toContainEqual(["set_header", "X-Custom-Source", "fuseone-gateway"])
    expect(run("copy-header", "request", { http_authorization: "Bearer t" }).actions)
      .toEqual([["set_header", "X-Original-Auth", "Bearer t"]])
    expect(run("copy-header", "request").actions).toEqual([])
    expect(run("reject-ip-range", "request", { remote_addr: "10.0.0.50" }).actions[0].slice(0, 2)).toEqual(["respond", 403])
    expect(run("reject-ip-range", "request", { remote_addr: "10.0.0.51" }).actions).toEqual([])
    expect(run("require-header", "request").actions[0].slice(0, 2)).toEqual(["respond", 401])
    expect(run("require-header", "request", { http_x_api_key: "k" }).actions).toEqual([])
    const body = run("transform-json-field", "body", {}, "{\"old_field\":1,\"password\":\"x\"}").out as string
    expect(JSON.parse(body)).toEqual({ new_field: 1 })
    expect(run("transform-json-field", "body", {}, "not json").out).toBeUndefined()
    expect(run("route-by-header", "request", { http_x_api_version: "v2", uri: "/orders" }).actions)
      .toEqual([["path", "/v2/orders"]])
    expect(run("maintenance-mode", "request").actions).toEqual([])
    const preflight = run("cors-preflight", "request", { http_origin: "https://app.example.com", request_method: "OPTIONS" })
    expect(preflight.actions[0].slice(0, 2)).toEqual(["respond", 204])
    expect(run("cors-preflight", "response", { http_origin: "https://evil.example" }).actions).toEqual([])
    const wrapped = run("response-wrapper", "body", { status: "200", route_id: "r1" }, "{\"a\":1}").out as string
    expect(JSON.parse(wrapped)).toMatchObject({ data: { a: 1 }, status: 200 })
  })
})

describe("declared phases", () => {
  it("finds function declarations and top-level var, as the gateway's global scope does", () => {
    expect(declaredPhases("function request(r) {}\nvar log = function (r) {}").phases).toEqual(["request", "log"])
    expect(declaredPhases("async function response(r) {}").phases).toEqual(["response"])
    // not on the global scope: never called
    const lexical = declaredPhases("const request = (r) => {}\nlet body = (r, t) => t")
    expect(lexical.phases).toEqual([])
    expect(lexical.unreachable).toEqual(["request", "body"])
    // comments and strings do not count
    expect(declaredPhases("// function request(r) {}\nconst s = \"function log(r)\"").phases).toEqual([])
  })

  it("adds a phase's skeleton once, after the code", () => {
    const once = addPhase("function request(r) {}\n", "body")
    expect(declaredPhases(once).phases).toEqual(["request", "body"])
    expect(addPhase(once, "body")).toBe(once)
    expect(declaredPhases(addPhase("", "log")).phases).toEqual(["log"])
  })

  it("maps the Lua calls a migration meets", () => {
    const lua = LUA_TO_SCRIPT.map((m) => m.lua).join("\n")
    for (const call of ["ngx.req.get_headers()", "ngx.req.set_header", "ngx.var.remote_addr", "ngx.exit", "ngx.log", "header_filter", "body_filter"]) {
      expect(lua).toContain(call)
    }
  })
})

describe("script editor", () => {
  it("opens the script plugin in its own editor; serverless policies in a read-only view", () => {
    expect(RICH_EDITOR_PLUGINS.has("script")).toBe(true)
    expect(RICH_EDITOR_PLUGINS.has("serverless-pre-function")).toBe(true)
  })

  it("shows the phases the source declares and keeps the other fields", async () => {
    const onChange = vi.fn()
    const config = { source: "function request(r) {\n  r.setHeader(\"x-a\", \"1\")\n}\n", timeout_ms: 50 }
    render(<ScriptEditor config={config} onChange={onChange} readOnly={false} policyName="script" />)
    expect(screen.getByTestId("script-phase-request").getAttribute("data-declared")).toBe("true")
    expect(screen.getByTestId("script-phase-body").getAttribute("data-declared")).toBe("false")

    fireEvent.click(screen.getByTestId("script-phase-body"))
    await waitFor(() => expect(onChange).toHaveBeenCalled())
    const added = onChange.mock.calls.at(-1)![0]
    expect(added.timeout_ms).toBe(50)
    expect(declaredPhases(added.source).phases).toEqual(["request", "body"])

    fireEvent.click(screen.getByRole("button", { name: /library/i }))
    fireEvent.click(screen.getByText("Require Specific Header"))
    const replaced = onChange.mock.calls.at(-1)![0]
    expect(replaced.source).toBe(SCRIPT_LIBRARY.find((s) => s.id === "require-header")!.code)
    expect(replaced.timeout_ms).toBe(50)

    // the limits and on_error stay in the editor
    expect(screen.getByText("On Error")).toBeTruthy()
  })

  it("warns about phases declared with const or let", () => {
    render(<ScriptEditor config={{ source: "const request = (r) => {}" }} onChange={vi.fn()} readOnly={false} policyName="script" />)
    expect(screen.getByRole("alert").textContent).toContain("request")
  })

  it("shows a Lua function read-only, with the way to the script plugin", () => {
    const onChange = vi.fn()
    render(
      <LegacyLuaEditor
        config={{ phase: "access", functions: ["return function(conf, ctx)\n  ngx.say(\"hi\")\nend"] }}
        onChange={onChange}
        readOnly={false}
        policyName="serverless-pre-function"
      />,
    )
    expect(screen.getByText(/ngx\.say\("hi"\)/)).toBeTruthy()
    expect(screen.getByRole("alert").textContent).toMatch(/does not run Lua/i)
    expect(screen.getByText("ngx.req.get_headers()")).toBeTruthy()
    expect(screen.queryByRole("textbox")).toBeNull()
    expect(onChange).not.toHaveBeenCalled()
  })
})
