// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen } from "./intl"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { TryItPanel } from "@/components/docs/try-it-panel"
import type { ParsedEndpoint } from "@/lib/openapi-parser"

// The panel must not depend on the portal session at all: a signed-in store
// is present here so that any use of it shows up in the requests.
vi.mock("@/stores/auth-store", () => ({
  useAuthStore: Object.assign(() => ({ token: "session-token", isAuthenticated: true }), {
    getState: () => ({ token: "session-token" }),
  }),
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const endpoint: ParsedEndpoint = {
  method: "GET",
  path: "/orders/{id}",
  tag: "orders",
  summary: "",
  description: "",
  parameters: [
    { name: "id", in: "path", required: true, example: "42" },
    { name: "X-Trace", in: "header", required: false },
  ],
  responses: [],
} as unknown as ParsedEndpoint

const fetchMock = vi.fn()
beforeEach(() => {
  fetchMock.mockResolvedValue(new Response("{}", { status: 200 }))
  vi.stubGlobal("fetch", fetchMock)
  localStorage?.setItem?.(
    "portal-auth",
    JSON.stringify({ state: { token: "session-token", isAuthenticated: true }, version: 0 }),
  )
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

async function send() {
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: /Send Request/ }))
  })
  expect(fetchMock).toHaveBeenCalledTimes(1)
  const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
  return { url, init, headers: new Headers(init.headers) }
}

describe("Try-It", () => {
  it("sends no credential unless one is typed for the request", async () => {
    render(<TryItPanel endpoint={endpoint} baseUrl="https://api.example.test" />)
    const { url, init, headers } = await send()
    expect(url).toBe("https://api.example.test/orders/42")
    expect(headers.has("authorization")).toBe(false)
    expect(headers.has("apikey")).toBe(false)
    expect(JSON.stringify(init)).not.toContain("session-token")
    expect(init.credentials).toBe("omit")
  })

  it("sends the key typed for the request, in the apikey header only", async () => {
    render(<TryItPanel endpoint={endpoint} baseUrl="https://api.example.test" />)
    fireEvent.change(screen.getByLabelText("API Key (optional)"), { target: { value: "typed-key" } })
    const { init, headers } = await send()
    expect(headers.get("apikey")).toBe("typed-key")
    expect(headers.has("authorization")).toBe(false)
    expect(JSON.stringify(init)).not.toContain("session-token")
    expect(init.credentials).toBe("omit")
  })

  it("does not offer the session as a credential and shows where the request goes", () => {
    render(<TryItPanel endpoint={endpoint} baseUrl="https://api.example.test" />)
    expect(screen.queryByPlaceholderText(/session/i)).toBeNull()
    expect(screen.getByText("https://api.example.test/orders/42")).toBeTruthy()
  })

  it("says the same in Portuguese", () => {
    render(<TryItPanel endpoint={endpoint} baseUrl="https://api.example.test" />, { locale: "pt-BR" })
    expect(screen.queryByPlaceholderText(/sessão/i)).toBeNull()
    expect(screen.getByLabelText("Chave de API (opcional)")).toBeTruthy()
    expect(screen.getByText("Destino")).toBeTruthy()
  })

  it("never supplies a header from an example or a query of the same name", async () => {
    const op: ParsedEndpoint = {
      ...endpoint,
      parameters: [
        ...endpoint.parameters,
        { name: "Authorization", in: "header", example: "example" },
        { name: "X-Trace", in: "query", example: "query-only" },
        { name: "ApiKey", in: "header", example: "example" },
      ],
    }
    render(<TryItPanel endpoint={op} baseUrl="https://api.example.test" />)
    const { headers, url } = await send()
    expect(url).toContain("X-Trace=query-only")
    expect(headers.has("Authorization")).toBe(false)
    expect(headers.has("X-Trace")).toBe(false)
    expect(headers.has("apikey")).toBe(false)
  })

  it("uses one explicit key field even if apikey is in the specification", async () => {
    const op: ParsedEndpoint = {
      ...endpoint,
      parameters: [...endpoint.parameters, { name: "apikey", in: "header", example: "example" }],
    }
    render(<TryItPanel endpoint={op} baseUrl="https://api.example.test" />)
    fireEvent.change(screen.getByLabelText("API Key (optional)"), { target: { value: "typed" } })
    const { headers } = await send()
    expect(headers.get("apikey")).toBe("typed")
  })

  it("consumes explicit credentials once, including manually entered headers", async () => {
    const op: ParsedEndpoint = {
      ...endpoint,
      parameters: [{ name: "Authorization", in: "header", description: "Manual header" }],
    }
    render(<TryItPanel endpoint={op} baseUrl="https://api.example.test" />)
    fireEvent.change(screen.getByLabelText("API Key (optional)"), { target: { value: "typed" } })
    fireEvent.change(screen.getByPlaceholderText("Manual header"), { target: { value: "manual" } })
    expect((await send()).headers.get("Authorization")).toBe("manual")
    fetchMock.mockClear().mockResolvedValueOnce(new Response("{}"))
    const second = await send()
    expect(second.headers.has("apikey")).toBe(false)
    expect(second.headers.has("Authorization")).toBe(false)
  })

  it("starts with a blank key when a different operation is selected", async () => {
    const { rerender } = render(<TryItPanel endpoint={endpoint} baseUrl="https://api.example.test" />)
    fireEvent.change(screen.getByLabelText("API Key (optional)"), { target: { value: "typed" } })
    rerender(<TryItPanel endpoint={{...endpoint, path: "/items"}} baseUrl="https://api.example.test" />)
    expect((await send()).headers.has("apikey")).toBe(false)
  })

  it("restricts a call to the destination on screen, including relative paths", async () => {
    render(<TryItPanel endpoint={endpoint} baseUrl="" />)
    const { url, init } = await send()
    expect(init.redirect).toBe("error")
    expect(url).toBe(new URL("/orders/42", document.baseURI).href)
    expect(screen.getByText(url)).toBeTruthy()
  })
})
