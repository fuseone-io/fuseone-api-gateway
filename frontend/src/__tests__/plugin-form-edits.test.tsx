// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { PluginFormRenderer } from "@/components/flow/plugin-form-renderer"
import { PLUGIN_FORM_REGISTRY, type PluginFormDef } from "@/lib/plugin-forms"

afterEach(cleanup)

it("shows what the gateway assumes without saving it", () => {
  const onChange = vi.fn()
  render(
    <PluginFormRenderer formDef={PLUGIN_FORM_REGISTRY["hmac-signature"]} config={{}} onChange={onChange} readOnly={false} />,
  )
  // Plain is the sender when none is set: its own settings are shown
  expect(screen.getByText("Algorithm")).toBeTruthy()
  expect(screen.getByText("Prefix")).toBeTruthy()
  expect(onChange).not.toHaveBeenCalled()
})

it("saves the form's cleanup of an edit, not the bare edit", () => {
  const onChange = vi.fn()
  const form: PluginFormDef = {
    pluginName: "t",
    groups: [{ title: "T", fields: [{ key: "name", label: "Name", type: "string" }] }],
    afterEdit: (next, key) => {
      if (key === "name") delete next.stale
      return next
    },
  }
  const config = { name: "a", stale: 1 }
  render(<PluginFormRenderer formDef={form} config={config} onChange={onChange} readOnly={false} />)
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "b" } })
  expect(onChange).toHaveBeenLastCalledWith({ name: "b" })
  // the configuration it was given is left as it was
  expect(config).toEqual({ name: "a", stale: 1 })
})

it("keeps the required ClickHouse table empty until the operator supplies it", () => {
  const onChange = vi.fn()
  const config = { endpoint_addr: "http://ch:8123" }
  render(
    <PluginFormRenderer formDef={PLUGIN_FORM_REGISTRY["clickhouse-logger"]} config={config} onChange={onChange} readOnly={false} />,
  )
  expect(screen.queryByDisplayValue("apisix_logs")).toBeNull()
  expect(onChange).not.toHaveBeenCalled()
  const table = screen.getByPlaceholderText("access_logs")
  fireEvent.change(table, { target: { value: '"access log"' } })
  expect(onChange).toHaveBeenLastCalledWith({ ...config, logtable: '"access log"' })
})

it("shows inherited HTTP callout timeouts without saving individual overrides", () => {
  const onChange = vi.fn()
  const config = { uri: "https://example.test", timeout: 150 }
  render(
    <PluginFormRenderer formDef={PLUGIN_FORM_REGISTRY["http-callout"]} config={config} onChange={onChange} readOnly={false} />,
  )
  expect(screen.queryAllByDisplayValue("3000")).toHaveLength(0)
  expect(screen.getAllByPlaceholderText("150")).toHaveLength(3)
  expect(onChange).not.toHaveBeenCalled()
  fireEvent.change(screen.getByDisplayValue("150"), { target: { value: "500" } })
  expect(onChange).toHaveBeenLastCalledWith({ ...config, timeout: 500 })
})

it("caps inherited connect and send values and keeps a read override", () => {
  const onChange = vi.fn()
  const config = { timeout: 60000, read_timeout: 1500 }
  render(
    <PluginFormRenderer formDef={PLUGIN_FORM_REGISTRY["http-callout"]} config={config} onChange={onChange} readOnly={false} />,
  )
  expect(screen.getAllByPlaceholderText("30000")).toHaveLength(2)
  expect(screen.getByDisplayValue("1500")).toHaveAttribute("placeholder", "60000")
  fireEvent.change(screen.getByDisplayValue("1500"), { target: { value: "" } })
  expect(JSON.parse(JSON.stringify(onChange.mock.lastCall?.[0]))).toEqual({ timeout: 60000 })
})
