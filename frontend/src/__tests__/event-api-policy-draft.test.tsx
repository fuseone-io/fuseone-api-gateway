// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, Suspense } from "react"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import EventApiDetailPage from "@/app/(dashboard)/events/event-apis/[id]/page"
import type { Policies } from "@/lib/event-api-policies"

const store = vi.hoisted(() => ({
  currentEventApi: {
    id: "orders", name: "Orders", description: "", slug: "orders", status: "draft",
    kafka_connection_id: "k", topic_name: "orders", context_path: "/events", consumer_group_prefix: "g",
    auto_offset_reset: "latest", plugins: {}, rest_produce: true, rest_consume: false, sse_enabled: true,
    websocket_enabled: false, websocket_publish: false, websocket_allowed_origins: [] as string[], webhook_enabled: false, schema_validation: false, deployments: [] as unknown[],
  },
  fetchEventApi: vi.fn(),
  // Like the store, a save answers the saved Event API.
  updateEventApi: vi.fn(async (_id: string, data: Record<string, unknown>) => ({ ...store.currentEventApi, ...data })),
}))

vi.mock("next/navigation", () => ({ useRouter: () => ({}) }))
vi.mock("next-intl", () => ({ useTranslations: () => (name: string) => name }))
vi.mock("@/lib/api-client", () => ({
  api: { listPermissions: async () => ({ data: [] }) },
  ApiError: class ApiError extends Error { status = 0 },
}))
vi.mock("@/stores/event-api-store", () => ({ useEventApiStore: () => store }))
vi.mock("@/stores/kafka-store", () => ({ useKafkaStore: () => ({ connections: [], fetchConnections: vi.fn() }) }))
vi.mock("@/stores/environment-store", () => ({
  useEnvironmentStore: () => ({ environments: [{ id: "dev", name: "Dev" }], activeEnvironmentId: "dev" }),
}))
vi.mock("@/stores/webhook-store", () => ({ useWebhookStore: () => ({ deliveries: [], webhooks: [] }) }))
vi.mock("@/components/events/event-api-policies", () => ({
  EventApiPolicies: ({ value, onChange }: { value: Policies; onChange: (v: Policies) => void }) => (
    <button onClick={() => onChange({ "key-auth": {} })}>{value["key-auth"] ? "edited" : "add policy"}</button>
  ),
}))

it("keeps an unsaved policy when a deployment refreshes the same Event API", async () => {
  const params = Promise.resolve({ id: "orders" })
  const page = () => <Suspense><EventApiDetailPage params={params} /></Suspense>
  let view!: ReturnType<typeof render>
  await act(async () => { view = render(page()) })
  fireEvent.click(await screen.findByText("add policy"))
  expect(screen.getByText("unsaved")).toBeTruthy()
  // The other settings in edit are kept too.
  fireEvent.change(screen.getByDisplayValue("Orders"), { target: { value: "Orders v2" } })

  // Like the store after deploy, replace the response with a new object.
  store.currentEventApi = { ...store.currentEventApi, deployments: [{ environment_id: "dev", deployed_at: "2026-12-28T13:00:00Z" }] }
  view.rerender(page())
  expect(screen.queryByText("edited")).toBeTruthy()
  expect(screen.getByDisplayValue("Orders v2")).toBeTruthy()
  fireEvent.click(screen.getByText("save"))
  await waitFor(() => expect(store.updateEventApi).toHaveBeenCalledWith("orders",
    expect.objectContaining({ name: "Orders v2", plugins: { "key-auth": {} } })))
})

it("loads the saved settings after a save, and those of another Event API", async () => {
  store.updateEventApi.mockImplementation(async (_id: string, data: Record<string, unknown>) => {
    store.currentEventApi = { ...store.currentEventApi, ...data, name: "Orders (saved)" }
    return store.currentEventApi
  })
  const params = Promise.resolve({ id: "orders" })
  const page = () => <Suspense><EventApiDetailPage params={params} /></Suspense>
  let view!: ReturnType<typeof render>
  await act(async () => { view = render(page()) })
  fireEvent.change(await screen.findByDisplayValue("Orders"), { target: { value: "Orders v2" } })
  await act(async () => { fireEvent.click(screen.getByText("save")) })
  view.rerender(page())
  // The answer of the save is what the form shows now.
  expect(screen.getByDisplayValue("Orders (saved)")).toBeTruthy()
  expect(screen.queryByText("unsaved")).toBeNull()

  store.currentEventApi = { ...store.currentEventApi, id: "payments", name: "Payments", plugins: { "jwt-auth": {} } }
  view.rerender(page())
  expect(screen.getByDisplayValue("Payments")).toBeTruthy()
  expect(screen.queryByText("unsaved")).toBeNull()
})

it("loads a newer copy of the same Event API while the form has no edits", async () => {
  store.currentEventApi = { ...store.currentEventApi, id: "orders", name: "Orders", plugins: {} }
  const params = Promise.resolve({ id: "orders" })
  const page = () => <Suspense><EventApiDetailPage params={params} /></Suspense>
  let view!: ReturnType<typeof render>
  await act(async () => { view = render(page()) })
  expect(await screen.findByDisplayValue("Orders")).toBeTruthy()
  // The page opened on the copy kept from an earlier visit; the fetch answers a newer one.
  store.currentEventApi = { ...store.currentEventApi, name: "Orders (renamed)", plugins: { "key-auth": {} } }
  view.rerender(page())
  expect(screen.getByDisplayValue("Orders (renamed)")).toBeTruthy()
  expect(screen.getByText("edited")).toBeTruthy()
  expect(screen.queryByText("unsaved")).toBeNull()
})

it("keeps a local rename without reverting policies and origins returned by a deploy", async () => {
  store.currentEventApi = { ...store.currentEventApi, id: "orders", name: "Orders", plugins: {},
    websocket_enabled: true, websocket_allowed_origins: [], deployments: [] }
  store.updateEventApi.mockClear()
  const params = Promise.resolve({ id: "orders" })
  const page = () => <Suspense><EventApiDetailPage params={params} /></Suspense>
  let view!: ReturnType<typeof render>
  await act(async () => { view = render(page()) })
  fireEvent.change(screen.getByDisplayValue("Orders"), { target: { value: "Orders v2" } })
  store.currentEventApi = { ...store.currentEventApi, plugins: { "key-auth": {} },
    websocket_allowed_origins: ["https://app.example.com"] }
  view.rerender(page())
  expect(screen.getByDisplayValue("Orders v2")).toBeTruthy()
  expect.soft(screen.queryByText("edited")).toBeTruthy()
  expect.soft(screen.queryByDisplayValue("https://app.example.com")).toBeTruthy()
  expect.soft(screen.queryByText("unsaved")).toBeNull()
  await act(async () => { fireEvent.click(screen.getByText("save")) })
  expect(store.updateEventApi).toHaveBeenCalledWith("orders", { name: "Orders v2" })
})

it("shows unsaved WebSocket edits and saves them without rewriting unchanged policies", async () => {
  store.currentEventApi = { ...store.currentEventApi, id: "orders", name: "Orders", plugins: { "key-auth": {} },
    websocket_enabled: true, websocket_publish: false, websocket_allowed_origins: [], deployments: [] }
  store.updateEventApi.mockClear()
  const params = Promise.resolve({ id: "orders" })
  await act(async () => { render(<Suspense><EventApiDetailPage params={params} /></Suspense>) })
  fireEvent.change(screen.getByLabelText("websocketOrigins"), { target: { value: "https://a.example" } })
  expect.soft(screen.queryByText("unsavedSettings")).toBeTruthy()
  await act(async () => { fireEvent.click(screen.getByText("save")) })
  expect(store.updateEventApi).toHaveBeenCalledWith("orders", { websocket_allowed_origins: ["https://a.example"] })
})
