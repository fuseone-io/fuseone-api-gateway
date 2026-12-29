// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, render } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import EventApiDetailPage from "@/app/(dashboard)/events/event-apis/[id]/page"

vi.mock("next/navigation", () => ({ useRouter: () => ({}) }))
vi.mock("next-intl", () => ({ useTranslations: () => (key: string) => key }))
vi.mock("@/lib/api-client", () => ({
  api: {
    listConsumerGroups: async () => [],
    getEventApiMetricsSummary: async () => null,
    listPermissions: async () => ({ data: [] }),
  },
}))
vi.mock("@/stores/kafka-store", () => ({
  useKafkaStore: () => ({ connections: [], fetchConnections: vi.fn() }),
}))
vi.mock("@/stores/environment-store", () => ({
  useEnvironmentStore: () => ({
    activeEnvironmentId: "prod",
    environments: [{ id: "prod", name: "Prod", sort_order: 0 }, { id: "dev", name: "Dev", sort_order: 1 }],
  }),
}))
vi.mock("@/stores/event-api-store", () => {
  const currentEventApi = {
    id: "orders", name: "Orders", slug: "orders", topic_name: "orders", status: "active",
    description: "", kafka_connection_id: "conn", consumer_group_prefix: "eg", auto_offset_reset: "latest",
    context_path: "/next", rest_produce: true, rest_consume: true, sse_enabled: false, websocket_enabled: false,
    webhook_enabled: false, schema_validation: false, websocket_publish: false,
    deployments: [
      { id: "a", environment_id: "dev", route_ids: ["d"], snapshot: {
        slug: "orders", context_path: "/dev", rest_consume: true,
      } },
      { id: "b", environment_id: "prod", route_ids: ["p", "s"], snapshot: {
        slug: "orders", context_path: "/live/", rest_produce: true, sse_enabled: true,
      } },
    ],
  }
  return { useEventApiStore: () => ({ currentEventApi, fetchEventApi: vi.fn() }) }
})

afterEach(cleanup)

it("shows the published path and only the protocols routed here and still enabled", async () => {
  // Produce is live at /live. Consume has no route in Prod, and SSE was disabled globally.
  const params = Promise.resolve({ id: "orders" })
  await act(async () => { render(<EventApiDetailPage params={params} />) })
  const endpoints = Array.from(document.querySelectorAll("code"), (node) => node.textContent)
  expect(endpoints.filter((path) => path?.includes("/orders/"))).toEqual(["/live/orders/produce"])
})
